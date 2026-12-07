package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/uuid"

	appsv1 "k8s.io/api/apps/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/medik8s/storage-based-remediation/v5/api/v1alpha1"
	"github.com/medik8s/storage-based-remediation/v5/internal/agent"
	"github.com/medik8s/storage-based-remediation/v5/internal/apihealth"
	"github.com/medik8s/storage-based-remediation/v5/internal/blockpernode"
	"github.com/medik8s/storage-based-remediation/v5/internal/bootunit"
	"github.com/medik8s/storage-based-remediation/v5/internal/controller"
	"github.com/medik8s/storage-based-remediation/v5/internal/hostlock"
	"github.com/medik8s/storage-based-remediation/v5/internal/mocks"
	"github.com/medik8s/storage-based-remediation/v5/internal/sbdprotocol"
	"github.com/medik8s/storage-based-remediation/v5/internal/watchdog"
)

// blockPerNodeScheme registers the types the BlockPerNode peer manager and
// the observation writer use. It is separate from the shared-storage scheme so
// the agent does not need the full operator scheme in this mode.
func blockPerNodeScheme() (*runtime.Scheme, error) {
	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		return nil, fmt.Errorf("add SBR types to scheme: %w", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		return nil, fmt.Errorf("add core types to scheme: %w", err)
	}
	if err := appsv1.AddToScheme(scheme); err != nil {
		return nil, fmt.Errorf("add apps types to scheme: %w", err)
	}
	if err := storagev1.AddToScheme(scheme); err != nil {
		return nil, fmt.Errorf("add storage types to scheme: %w", err)
	}
	if err := coordinationv1.AddToScheme(scheme); err != nil {
		return nil, fmt.Errorf("add coordination types to scheme: %w", err)
	}
	return scheme, nil
}

// newBlockPerNodeClient returns a direct, uncached client for the observation
// writer. It must not depend on the peer manager cache: the writer has to keep
// working while the peer manager is starting or recovering.
func newBlockPerNodeClient(restConfig *rest.Config) (client.Client, error) {
	scheme, err := blockPerNodeScheme()
	if err != nil {
		return nil, err
	}
	return client.New(restConfig, client.Options{Scheme: scheme})
}

// startBlockPerNodePeerManager starts the API-side peer controller before the
// local probe is opened. Its lifetime is tied to ctx, not to probe I/O. This
// is the AGT-03 separation point; the full peer claim/cleanup policy remains
// SAF-02/06/07/08/09 work.
func startBlockPerNodePeerManager(
	ctx context.Context,
	restConfig *rest.Config,
	nodeID uint16,
	nodeName, configName, namespace string,
	log logr.Logger,
) error {
	if restConfig == nil {
		var err error
		restConfig, err = ctrl.GetConfig()
		if err != nil {
			return fmt.Errorf("get Kubernetes config: %w", err)
		}
	}
	scheme, err := blockPerNodeScheme()
	if err != nil {
		return err
	}
	ctrl.SetLogger(log)
	mgr, err := ctrl.NewManager(restConfig, ctrl.Options{Scheme: scheme})
	if err != nil {
		return fmt.Errorf("create peer manager: %w", err)
	}
	recorder := mgr.GetEventRecorderFor("sbr-agent-blockpernode-peer")
	reconciler := &controller.SBRRemediationReconciler{
		Client:   mgr.GetClient(),
		Scheme:   mgr.GetScheme(),
		Recorder: recorder,
	}
	// The shared SBD devices do not exist in BlockPerNode. The reconciler
	// guards fencing on nil devices; probe publication is handled separately.
	reconciler.SetSBRDevices(nil, nil)
	reconciler.SetOwnNodeInfo(nodeID, nodeName)
	reconciler.SetSBRConfigRef(configName, namespace)
	if err := reconciler.SetupWithManager(mgr, namespace); err != nil {
		return fmt.Errorf("setup peer controller: %w", err)
	}
	go func() {
		if err := mgr.Start(ctx); err != nil && ctx.Err() == nil {
			log.Error(err, "BlockPerNode peer manager stopped")
		}
	}()
	return nil
}

// runBlockPerNodeMode starts the peer manager first, then the private probe.
// A probe open or I/O failure is reported but never cancels the peer manager;
// the probe is retried while the process remains alive.
func runBlockPerNodeMode(
	ctx context.Context,
	restConfig *rest.Config,
	devicePath, watchdogPath, nodeName, configName, namespace string,
	nodeID uint16,
	interval, timeout time.Duration,
	maxFailures int,
	detectOnly bool,
	journal *bootunit.Journal,
	log logr.Logger,
) error {
	if configName == "" {
		configName = strings.TrimSpace(os.Getenv("SBR_CONFIG_NAME"))
	}
	if restConfig == nil {
		var err error
		restConfig, err = ctrl.GetConfig()
		if err != nil {
			return fmt.Errorf("get Kubernetes config: %w", err)
		}
	}
	if err := startBlockPerNodePeerManager(ctx, restConfig, nodeID, nodeName, configName, namespace, log); err != nil {
		return err
	}
	// One process owns the host watchdog and journal. The peer controller
	// above keeps running when this process loses the host lock.
	lock, err := hostlock.Acquire()
	if err != nil {
		if errors.Is(err, hostlock.ErrConflict) || errors.Is(err, hostlock.ErrUnsupported) {
			log.Error(err, "BlockPerNode host lock is unavailable; peer controller continues without local watchdog or journal",
				"reason", "LocalAgentConflict")
			<-ctx.Done()
			return nil
		}
		return fmt.Errorf("acquire BlockPerNode host lock: %w", err)
	}
	defer func() {
		if err := lock.Release(); err != nil {
			log.Error(err, "Release BlockPerNode host lock")
		}
	}()
	if journal == nil {
		journal = openNodeJournal(log)
	}
	if journal == nil {
		log.Info("BlockPerNode journal is unavailable; reboot history is Unknown until a later AGT-06/09 slice wires it")
	}
	observationClient, err := newBlockPerNodeClient(restConfig)
	if err != nil {
		log.Error(err, "Cannot create BlockPerNode observation client; the storage condition will not be published")
	}
	var apiChecker *apihealth.Checker
	if observationClient != nil {
		apiChecker = apihealth.New(newBlockPerNodeAPIProbe(observationClient, nodeName), timeout, *totalOutageGracePeriodFlag)
	}
	wd, wdCancel, wdDone := startBlockPerNodeWatchdog(ctx, watchdogPath, detectOnly, *watchdogTestOnly, log)
	if wd != nil {
		defer func() {
			if err := wd.Close(); err != nil {
				log.Error(err, "Close BlockPerNode watchdog")
			}
		}()
	}
	if wdCancel != nil {
		defer func() {
			wdCancel()
			<-wdDone
		}()
	}

	producer := sbdprotocol.Producer{
		BootID:      readBootID(),
		Incarnation: uuid.New(),
	}

	retry := time.NewTicker(interval)
	defer retry.Stop()
	for {
		device, reason, err := blockpernode.OpenProbe(devicePath, true)
		if err != nil {
			log.Error(err, "BlockPerNode probe is unavailable; peer manager continues",
				"devicePath", devicePath, "reason", reason)
			select {
			case <-ctx.Done():
				return nil
			case <-retry.C:
				continue
			}
		}
		probe, err := blockpernode.NewProbe(device, interval, timeout, maxFailures, producer)
		if err != nil {
			_ = device.Close()
			return fmt.Errorf("create BlockPerNode probe: %w", err)
		}
		log.Info("Starting BlockPerNode private probe", "devicePath", devicePath,
			"interval", interval, "timeout", timeout, "maxFailures", maxFailures)
		probeDone := make(chan struct{})
		go func() {
			defer close(probeDone)
			probe.Run(ctx)
		}()
		go func() {
			sentinel := time.NewTicker(interval)
			defer sentinel.Stop()
			for {
				if status := probe.Status(); status.Healthy {
					if err := createPreflightSentinel(); err == nil {
						return
					} else {
						log.Error(err, "Create BlockPerNode readiness sentinel; retrying")
					}
				}
				select {
				case <-ctx.Done():
					return
				case <-sentinel.C:
				}
			}
		}()
		if observationClient != nil {
			go runAgentObservationLoop(ctx, observationClient, nodeName,
				producer, interval, maxFailures, probe, log)
		}
		if apiChecker != nil {
			go apiChecker.Run(ctx, interval,
				func() bool { return probe.Status().Failures >= maxFailures },
				func(status apihealth.Status) {
					log.Info("BlockPerNode API reachability changed",
						"result", status.Result, "reason", status.Reason,
						"combinedOutage", status.CombinedOutage,
						"apiUnavailableFor", status.APIUnavailableFor.String())
				})
		}
		<-ctx.Done()
		<-probeDone
		// Do not close the device here. A kernel read/write may still be
		// blocked after Run returns; closing underneath it is unsafe. The
		// process exits after this function, which closes the descriptor.
		status := probe.Status()
		log.Info("BlockPerNode probe stopped", "healthy", status.Healthy,
			"failures", status.Failures, "reason", status.Reason)
		return nil
	}
}

// startBlockPerNodeWatchdog qualifies and starts the watchdog feeder. An
// invalid or unusable device returns no watchdog: the agent continues local
// probing and condition publication without watchdog coverage.
func startBlockPerNodeWatchdog(
	ctx context.Context,
	path string,
	detectOnly, testOnly bool,
	log logr.Logger,
) (mocks.WatchdogInterface, context.CancelFunc, chan struct{}) {
	var wd mocks.WatchdogInterface
	switch {
	case detectOnly || testOnly:
		wd = mocks.NewMockWatchdog(path)
	default:
		qualification, err := watchdog.Qualify(path)
		if err != nil {
			log.Error(err, "BlockPerNode watchdog is not qualified; continuing without watchdog coverage",
				"reason", "WatchdogDeviceInvalid")
			return nil, nil, nil
		}
		real, err := watchdog.NewWithLogger(path, log)
		if err != nil {
			log.Error(err, "Open BlockPerNode watchdog; continuing without watchdog coverage",
				"reason", "WatchdogDeviceInvalid", "identity", qualification.Identity)
			return nil, nil, nil
		}
		wd = real
	}
	wdTimeout, err := wd.Timeout()
	if err != nil {
		log.Error(err, "Read BlockPerNode watchdog timeout; continuing without watchdog coverage")
		_ = wd.Close()
		return nil, nil, nil
	}
	petInterval, err := blockPerNodePetInterval(wdTimeout)
	if err != nil {
		log.Error(err, "BlockPerNode watchdog timeout is not usable; continuing without watchdog coverage")
		_ = wd.Close()
		return nil, nil, nil
	}
	wdCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(petInterval)
		defer ticker.Stop()
		for {
			select {
			case <-wdCtx.Done():
				return
			case <-ticker.C:
				if err := wd.Pet(); err != nil {
					log.Error(err, "Pet BlockPerNode watchdog")
				}
			}
		}
	}()
	return wd, cancel, done
}

// runAgentObservationLoop publishes the local storage condition independently
// of probe I/O, journal writes and watchdog feeds. A failed API call is
// retried on the next tick; it never cancels the probe or the watchdog.
func runAgentObservationLoop(
	ctx context.Context,
	c client.Client,
	nodeName string,
	producer sbdprotocol.Producer,
	interval time.Duration,
	maxFailures int,
	probe *blockpernode.Probe,
	log logr.Logger,
) {
	writer, err := blockpernode.NewAgentObservationWriter(
		c, nodeName, producer, maxFailures, interval, log)
	if err != nil {
		log.Error(err, "Cannot start BlockPerNode storage condition writer")
		return
	}
	publish := func() {
		if err := writer.Publish(ctx, probe.Status); err != nil && ctx.Err() == nil {
			log.Error(err, "Publish BlockPerNode storage condition")
		}
	}
	publish()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			publish()
		}
	}
}

// blockPerNodePetInterval derives the watchdog feed interval from the
// discovered timeout and enforces the shared startup safety margin: the
// timeout must be at least three minimum pet intervals.
func blockPerNodePetInterval(timeout time.Duration) (time.Duration, error) {
	if timeout < agent.MinWatchdogTimeout {
		return 0, fmt.Errorf("watchdog timeout %s is below the minimum %s", timeout, agent.MinWatchdogTimeout)
	}
	petInterval := timeout / agent.PetIntervalMultiple
	if petInterval < agent.MinPetInterval {
		petInterval = agent.MinPetInterval
	}
	return petInterval, nil
}

// newBlockPerNodeAPIProbe performs an uncached live Node read and verifies
// that the response still describes this process's Node.
func newBlockPerNodeAPIProbe(c client.Client, nodeName string) func(context.Context) error {
	var mu sync.Mutex
	var uid types.UID
	return func(ctx context.Context) error {
		node := &corev1.Node{}
		if err := c.Get(ctx, client.ObjectKey{Name: nodeName}, node); err != nil {
			return err
		}
		mu.Lock()
		defer mu.Unlock()
		if node.Name != nodeName {
			return apihealth.ErrIdentityMismatch
		}
		if uid == "" {
			uid = node.UID
			return nil
		}
		if node.UID != uid {
			return apihealth.ErrIdentityMismatch
		}
		return nil
	}
}

func readBootID() uuid.UUID {
	raw, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err == nil {
		if id, err := uuid.Parse(strings.TrimSpace(string(raw))); err == nil {
			return id
		}
	}
	return uuid.New()
}
