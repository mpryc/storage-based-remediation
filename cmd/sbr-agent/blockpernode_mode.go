package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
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
	"github.com/medik8s/storage-based-remediation/v5/internal/budget"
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
	rebootMethod string,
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
	var healthySince atomic.Int64
	bootUnitNodeUID := setupBlockPerNodeBootUnit(ctx, observationClient, nodeName, journal, detectOnly, log)
	rebootManager, committed := startBlockPerNodeRebootManager(
		ctx, journal, observationClient, nodeName, configName, namespace,
		detectOnly, rebootMethod, wdCancel, log)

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
				producer, interval, maxFailures, probe, committed.Load, log)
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
		if rebootManager != nil {
			go runBlockPerNodeRebootLoop(ctx, rebootManager, apiChecker, probe, maxFailures, interval, log)
		}
		go trackBlockPerNodeHealth(ctx, probe, rebootManager,
			*autonomousRebootRecoveryPeriodFlag, interval, &healthySince)
		startBlockPerNodeRejoin(ctx, observationClient, nodeName, configName, namespace,
			journal, bootUnitNodeUID, &healthySince, log)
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

// startBlockPerNodeRebootManager loads the journal budget and any reboot
// decision for this boot. The returned committed flag is shared with the
// condition writer so a committed boot never clears the condition.
func startBlockPerNodeRebootManager(
	ctx context.Context,
	journal *bootunit.Journal,
	c client.Client,
	nodeName, configName, namespace string,
	detectOnly bool,
	rebootMethod string,
	wdCancel context.CancelFunc,
	log logr.Logger,
) (*blockpernode.RebootManager, *atomic.Bool) {
	committed := &atomic.Bool{}
	if journal == nil {
		return nil, committed
	}
	nodeUID, configUID := blockPerNodeIdentity(ctx, c, nodeName, configName, namespace, log)
	manager := &blockpernode.RebootManager{
		Journal: journal, NodeUID: nodeUID, ConfigUID: configUID,
		BootID:      func() string { return readBootID().String() },
		Log:         log,
		DetectOnly:  detectOnly || rebootMethod == RebootMethodNone,
		NewIncident: bootunit.NewIncidentID,
		NewEpoch:    budget.NewLocalEpochID,
		CreateFlag:  bootunit.CreateArmingFlag,
		StopFeeding: func() {
			if wdCancel != nil {
				wdCancel()
			}
		},
		OnCommitted: func() { committed.Store(true) },
		Reboot:      func(reason string) { rebootBlockPerNode(rebootMethod, reason, log) },
	}
	if err := manager.Load(ctx); err != nil {
		log.Error(err, "Cannot load the BlockPerNode reboot journal")
	}
	return manager, committed
}

// setupBlockPerNodeBootUnit installs and gates the pre-kubelet unit in
// BlockPerNode mode. It runs after the host lock and journal are established.
func setupBlockPerNodeBootUnit(
	ctx context.Context,
	c client.Client,
	nodeName string,
	journal *bootunit.Journal,
	detectOnly bool,
	log logr.Logger,
) string {
	if c == nil || !*bootUnitEnabled {
		return ""
	}
	setupCtx, cancel := context.WithTimeout(ctx, bootUnitSetupTimeout)
	defer cancel()
	nodeUID, err := maybeSetupBootUnit(setupCtx, c, nodeName, journal,
		detectOnly, *bootUnitEnabled, *bootUnitTimeoutFlag)
	if err != nil {
		log.Error(err, "BlockPerNode boot unit setup failed; continuing with degraded rejoin protection")
		return ""
	}
	return nodeUID
}

// startBlockPerNodeRejoin starts the release loop that uncordons a
// keyed boot-unit cordon after sustained healthy storage with no CR.
func startBlockPerNodeRejoin(
	ctx context.Context,
	c client.Client,
	nodeName, configName, namespace string,
	journal *bootunit.Journal,
	fallbackNodeUID string,
	healthySince *atomic.Int64,
	log logr.Logger,
) {
	if c == nil || !*bootUnitEnabled {
		return
	}
	nodeUID, _ := blockPerNodeIdentity(ctx, c, nodeName, configName, namespace, log)
	if nodeUID == "" {
		nodeUID = fallbackNodeUID
	}
	var armingClearer blockpernode.ArmingClearer
	if journal != nil {
		armingClearer = journal
	}
	releaser := &blockpernode.RejoinReleaser{
		Client: c, NodeName: nodeName, NodeUID: nodeUID,
		Journal: armingClearer, RecoveryPeriod: *autonomousRebootRecoveryPeriodFlag,
		HealthyFor: func() (time.Duration, bool) {
			since := healthySince.Load()
			if since == 0 {
				return 0, false
			}
			return time.Since(time.Unix(0, since)), true
		},
		Log: log,
	}
	go runBlockPerNodeRejoinLoop(ctx, releaser, log)
}

// trackBlockPerNodeHealth maintains the sustained-health clock and clears
// the reset-budget epoch after the configured recovery period.
func trackBlockPerNodeHealth(
	ctx context.Context,
	probe *blockpernode.Probe,
	manager *blockpernode.RebootManager,
	recoveryPeriod time.Duration,
	interval time.Duration,
	healthySince *atomic.Int64,
) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !probe.Status().Healthy {
				healthySince.Store(0)
				continue
			}
			if healthySince.Load() == 0 {
				healthySince.Store(time.Now().UnixNano())
			}
			if manager != nil {
				manager.ObserveHealthySince(time.Unix(0, healthySince.Load()), time.Now(), recoveryPeriod)
			}
		}
	}
}

// runBlockPerNodeRejoinLoop releases the boot unit's keyed cordon after
// sustained healthy storage when no remediation CR claimed the Node.
func runBlockPerNodeRejoinLoop(ctx context.Context, releaser *blockpernode.RejoinReleaser, log logr.Logger) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			released, err := releaser.Release(ctx)
			if err != nil {
				log.Error(err, "Cannot evaluate the BlockPerNode rejoin-cordon release; retrying")
				continue
			}
			if released {
				log.Info("Released the boot unit's cordon after a healthy rejoin with no remediation CR")
				return
			}
		}
	}
}

// blockPerNodeIdentity binds the journal budget and decision to the Node and
// configuration that own this agent. Empty values are treated as unbound by
// the budget, never as another identity.
func blockPerNodeIdentity(
	ctx context.Context,
	c client.Client,
	nodeName, configName, namespace string,
	log logr.Logger,
) (nodeUID, configUID string) {
	if c == nil {
		return "", ""
	}
	node := &corev1.Node{}
	if err := c.Get(ctx, client.ObjectKey{Name: nodeName}, node); err != nil {
		log.V(1).Info("Cannot read own Node UID; the reset budget will be unbound", "error", err.Error())
	} else {
		nodeUID = string(node.UID)
	}
	if configName == "" || namespace == "" {
		return nodeUID, ""
	}
	config := &v1alpha1.StorageBasedRemediationConfig{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: configName}, config); err != nil {
		log.V(1).Info("Cannot read SBR configuration UID; the reset budget will be unbound", "error", err.Error())
		return nodeUID, ""
	}
	return nodeUID, string(config.UID)
}

// runBlockPerNodeRebootLoop evaluates the reset decision table on the probe
// and API clocks. It never restarts feeding after a commitment.
func runBlockPerNodeRebootLoop(
	ctx context.Context,
	manager *blockpernode.RebootManager,
	apiChecker *apihealth.Checker,
	probe *blockpernode.Probe,
	maxFailures int,
	interval time.Duration,
	log logr.Logger,
) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		var apiUnavailable, combined bool
		if apiChecker != nil {
			status := apiChecker.Snapshot()
			apiUnavailable = status.Result == apihealth.Unavailable
			combined = status.CombinedOutage
		}
		storageUnhealthy := probe.Status().Failures >= maxFailures
		switch manager.Decide(storageUnhealthy, apiUnavailable, combined) {
		case blockpernode.DecisionReset:
			if err := manager.Commit(ctx, "combined storage and API outage"); err != nil {
				log.Error(err, "Cannot commit the BlockPerNode autonomous reset")
			}
		case blockpernode.DecisionReport:
			log.V(1).Info("BlockPerNode autonomous reset is not permitted",
				"reason", manager.ExhaustedReason(),
				"storageUnhealthy", storageUnhealthy, "apiUnavailable", apiUnavailable)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// rebootBlockPerNode executes the configured reset after the decision is
// durable.
func rebootBlockPerNode(method, reason string, log logr.Logger) {
	switch method {
	case RebootMethodNone:
		log.Error(nil, "BlockPerNode reset disabled by reboot method none", "reason", reason)
		return
	case RebootMethodSystemctlReboot:
		commands := []string{
			"systemctl reboot --force --force",
			"nsenter -m/proc/1/ns/mnt -- systemctl reboot --force --force",
			"reboot -f",
			"nsenter -m/proc/1/ns/mnt -- reboot -f",
			"sh -c 'echo b > /proc/sysrq-trigger'",
		}
		for i, command := range commands {
			log.Error(nil, "Attempting BlockPerNode reboot", "method", i+1, "command", command)
			parts := strings.Fields(command)
			if strings.HasPrefix(command, "sh -c ") {
				parts = []string{"sh", "-c", "echo b > /proc/sysrq-trigger"}
			}
			if err := exec.Command(parts[0], parts[1:]...).Run(); err == nil {
				return
			}
		}
		panic(fmt.Sprintf("BlockPerNode self-fencing reboot failed: %s", reason))
	default:
		panic(fmt.Sprintf("BlockPerNode self-fencing: %s", reason))
	}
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
	rebootCommitted func() bool,
	log logr.Logger,
) {
	writer, err := blockpernode.NewAgentObservationWriter(
		c, nodeName, producer, maxFailures, interval, log)
	if err != nil {
		log.Error(err, "Cannot start BlockPerNode storage condition writer")
		return
	}
	if rebootCommitted != nil {
		writer.RebootCommitted = rebootCommitted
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
