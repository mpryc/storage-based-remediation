/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package watchdogsafety implements the agent-side watchdog-safety
// machinery for SBR: the nowayout probe reporting, the arming policy, the
// live disarm (maintenance mode) lifecycle wiring, and the per-node
// reporting (annotations, node condition, metrics, events) that the
// operator's config-CR controller aggregates.
package watchdogsafety

import (
	"context"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/medik8s/common/pkg/watchdoginfo"

	"github.com/medik8s/storage-based-remediation/v5/api/v1alpha1"
)

// Agent-written node annotations: the per-node watchdog truth the config-CR
// controller aggregates. Keys are namespaced by the operator, values are
// shared vocabulary with pkg/watchdoginfo.
const (
	// WatchdogStateAnnotation carries the watchdog state:
	// armed|disarmed|nowayout-hold|unarmed-blocked|unknown.
	WatchdogStateAnnotation = "storage-based-remediation.medik8s.io/watchdog-state"
	// WatchdogNowayoutAnnotation carries the nowayout finding:
	// true|false|unknown.
	WatchdogNowayoutAnnotation = "storage-based-remediation.medik8s.io/watchdog-nowayout"
	// WatchdogObservedGenerationAnnotation carries the config CR
	// metadata.generation the agent acted on.
	WatchdogObservedGenerationAnnotation = "storage-based-remediation.medik8s.io/watchdog-observed-generation"
	// WatchdogReportTimeAnnotation carries the RFC3339 report timestamp.
	WatchdogReportTimeAnnotation = "storage-based-remediation.medik8s.io/watchdog-report-time"
	// WatchdogDisarmBlockedByAnnotation carries the comma-separated
	// remediation CR names holding a disarm request back.
	WatchdogDisarmBlockedByAnnotation = "storage-based-remediation.medik8s.io/watchdog-disarm-blocked-by"
	// WatchdogDeviceAnnotation carries the resolved device node path.
	WatchdogDeviceAnnotation = "storage-based-remediation.medik8s.io/watchdog-device"
)

// SBRWatchdogArmedConditionType is the per-node condition maintained by the
// agent (the SBRStorageUnhealthy precedent). Rendered in
// `kubectl describe node` and the OCP console Node tab.
const SBRWatchdogArmedConditionType = "SBRWatchdogArmed"

// Condition reasons on the SBRWatchdogArmed node condition.
const (
	ReasonArmed            = "Armed"
	ReasonDisarmedByConfig = "DisarmedByConfig"
	ReasonNowayoutHold     = "NowayoutHold"
	ReasonUnarmedBlocked   = "UnarmedBlocked"
	ReasonDeviceHeld       = "DeviceHeld"
	ReasonWatchdogMissing  = "WatchdogUnavailable"
)

// Event reasons.
const (
	EventReasonWatchdogNowayoutDetected = "WatchdogNowayout"
	EventReasonWatchdogDisarmed         = "WatchdogDisarmed"
	EventReasonWatchdogArmed            = "WatchdogArmed"
	EventReasonWatchdogDisarmBlocked    = "WatchdogDisarmBlocked"
	EventReasonRemediationDeferred      = "RemediationDeferred"
)

// ReportInterval is how often agents refresh their node annotations so the
// controller can distinguish fresh reports from stale ones.
const ReportInterval = watchdoginfo.DefaultReportInterval

// FreshnessWindow is the controllers' aggregation parameter.
const FreshnessWindow = watchdoginfo.DefaultFreshnessWindow

var (
	nowayoutMetric = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "medik8s_watchdog_nowayout",
		Help: "1 when the watchdog device this agent uses is nowayout (can never be stopped once started), 0 when it can be stopped; unknown states read 1 (treated conservatively)",
	}, []string{"device"})
	armedMetric = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "medik8s_watchdog_armed",
		Help: "1 when this node's watchdog fencing is live (agent holds and pets the device), 0 otherwise",
	}, []string{"node"})
	nowayoutHoldMetric = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "medik8s_watchdog_nowayout_hold",
		Help: "1 when this node is in nowayout-hold: the armed nowayout watchdog could not be stopped, the agent pets it forever and fencing is suppressed; only a node reboot clears it",
	}, []string{"node"})
	disarmActiveMetric = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "medik8s_watchdog_disarm_active",
		Help: "1 while this node is in watchdog maintenance mode (fencing suppressed); alert when active for more than 24h",
	}, []string{"node"})
)

func init() {
	metrics.Registry.MustRegister(nowayoutMetric, armedMetric, nowayoutHoldMetric, disarmActiveMetric)
}

// Device is the watchdog-safety surface of the SBR watchdog: the concrete
// *watchdog.Watchdog implements it (mocks pass a no-op watchdog instead,
// exactly like detect-only mode).
type Device interface {
	Pet() error
	// Close writes the magic close 'V' and closes the device.
	Close() error
	// Open (re)opens a closed device (the re-arm path).
	Open() error
	Path() string
	Timeout() (time.Duration, error)
	// ProbeNowayout returns the sysfs-authoritative nowayout finding.
	ProbeNowayout(prober *watchdoginfo.Prober) watchdoginfo.Nowayout
}

// Config configures the agent-side watchdog safety manager.
type Config struct {
	// NodeName is the name of the node this agent runs on.
	NodeName string
	// Namespace is the deployment namespace (config CR location).
	Namespace string
	// ConfigName is the config CR name (may be empty for discovery).
	ConfigName string
	// Device is the agent's watchdog (nil for detect-only/no-op agents).
	Device Device
	// DetectOnlyMode reports whether the agent runs detection-only
	// (never armed; probe results are informational, disarm is a
	// reported no-op).
	DetectOnlyMode bool
	// UnarmedBlockedByPolicy reports that the startup arming gate
	// (watchdogNowayoutPolicy: Refuse) deliberately left the node
	// without a watchdog: no device was ever opened. Reported as
	// unarmed-blocked (detection-only node by design).
	UnarmedBlockedByPolicy bool
	// Client reads/writes through the agent's manager.
	Client client.Client
	// Reader bypasses the cache where needed.
	Reader client.Reader
	// Recorder emits events (may be nil).
	Recorder record.EventRecorder
	// Logger receives logs.
	Logger logr.Logger
	// Prober verifies disarms and probes nowayout; defaults to the
	// production paths (tests inject a fixture).
	Prober *watchdoginfo.Prober
	// StartupConfig is the config read BEFORE the device was opened.
	StartupConfig AgentConfig
}

// AgentConfig is the watchdog-relevant configuration read from the config CR.
type AgentConfig struct {
	Mode           watchdoginfo.Mode
	NowayoutPolicy watchdoginfo.NowayoutPolicy
	DisarmPolicy   watchdoginfo.DisarmPolicy
	Generation     int64
}

// Manager owns the agent-side watchdog safety machinery (see the SNR
// twin of this package for the detailed contract).
type Manager struct {
	cfg          Config
	lifecycle    *watchdoginfo.Lifecycle
	log          logr.Logger
	prober       *watchdoginfo.Prober
	reportSignal chan struct{}

	currentGeneration int64
	lastState         watchdoginfo.NodeState
	lastReportedGen   int64

	// maintainceRequested is set when a disarm was requested but no
	// lifecycle could be attached (no-op watchdog: detect-only or a
	// refused arming): those agents report disarm as a no-op.
	noopDisarm atomic.Bool
}

// New creates the manager. When the device supports the full lifecycle
// surface, the common maintenance lifecycle is attached; otherwise
// (detect-only, no-op watchdog) the manager reports only.
func New(cfg Config) *Manager {
	if cfg.Logger.GetSink() == nil {
		cfg.Logger = logr.Discard()
	}
	prober := cfg.Prober
	if prober == nil {
		prober = watchdoginfo.NewProber()
	}
	m := &Manager{
		cfg:          cfg,
		log:          cfg.Logger.WithName("watchdog-safety"),
		prober:       prober,
		reportSignal: make(chan struct{}, 1),
	}
	m.currentGeneration = cfg.StartupConfig.Generation

	if cfg.Device == nil || cfg.DetectOnlyMode {
		// Detect-only agents never arm: disarm requests are reported
		// no-ops; the probe result stays informational. A
		// policy-refused agent (no device was ever opened) reports
		// unarmed-blocked - the node runs detection-only by design.
		m.noopDisarm.Store(true)
		return m
	}

	initial, held := m.startupState()
	m.lifecycle = watchdoginfo.NewLifecycle(watchdoginfo.LifecycleConfig{
		Device:        &deviceAdapter{device: cfg.Device, prober: prober, policy: &m.cfg.StartupConfig.NowayoutPolicy},
		DevicePath:    cfg.Device.Path(),
		Prober:        prober,
		Gate:          m.inFlightRemediationGate,
		InitialState:  initial,
		InitiallyHeld: held,
		Logger:        m.log,
		OnChange:      func(watchdoginfo.StateChange) { m.triggerReport() },
	})
	m.lifecycle.SetAllowWithWarning(cfg.StartupConfig.DisarmPolicy == watchdoginfo.DisarmPolicyAllowWithWarning)
	return m
}

// startupState derives the lifecycle's initial state from the startup
// config: an agent restarting while the config says Disarmed must not open
// a stopped device (its caller guarantees that); a running nowayout device
// is adopted into nowayout-hold.
func (m *Manager) startupState() (watchdoginfo.NodeState, bool) {
	if m.cfg.StartupConfig.Mode == watchdoginfo.ModeDisarmed {
		nowayout := m.cfg.Device.ProbeNowayout(m.prober)
		verification := m.prober.VerifyDisarmed(m.cfg.Device.Path())
		if verification == watchdoginfo.DisarmStillActive ||
			(verification == watchdoginfo.DisarmUnknown && nowayout.Value == watchdoginfo.NowayoutTrue) {
			return watchdoginfo.NodeStateNowayoutHold, true
		}
		return watchdoginfo.NodeStateDisarmed, false
	}
	if !m.cfg.StartupConfig.NowayoutPolicy.AllowsArming(
		m.cfg.Device.ProbeNowayout(m.prober).Value) {
		// Policy refuses: the caller never opened the device (or the
		// watchdog start left it closed). SBR has no software-reboot
		// fallback - the node is detection-only by design; a re-arm
		// re-checks the policy.
		return watchdoginfo.NodeStateUnarmedBlocked, false
	}
	return watchdoginfo.NodeStateArmed, false
}

// Lifecycle returns the maintenance lifecycle (nil for no-op agents).
func (m *Manager) Lifecycle() *watchdoginfo.Lifecycle { return m.lifecycle }

// FencingAllowed reports whether self-initiated fencing may run: while
// maintenance mode is active no watchdog stop-petting and no forced reboot
// happens. No-op agents (detect-only) never fence anyway.
func (m *Manager) FencingAllowed() bool {
	if m.lifecycle != nil {
		return !m.lifecycle.MaintenanceMode()
	}
	if m.noopDisarm.Load() {
		return false
	}
	return true
}

// ReadConfig reads the watchdog-relevant configuration from the config CR
// (by name, or the first one in the namespace when the name is empty).
// A missing CR or a read error yields the defaults: absent = current
// behavior (Armed, WarnAndArm, Block).
func ReadConfig(reader client.Reader, namespace, configName string) AgentConfig {
	configs := &v1alpha1.StorageBasedRemediationConfigList{}
	if err := reader.List(context.Background(), configs, client.InNamespace(namespace)); err != nil {
		return defaultAgentConfig()
	}
	var config *v1alpha1.StorageBasedRemediationConfig
	for i := range configs.Items {
		if configName == "" || configs.Items[i].Name == configName {
			config = &configs.Items[i]
			break
		}
	}
	if config == nil {
		return defaultAgentConfig()
	}
	return AgentConfig{
		Mode:           watchdoginfo.Mode(config.Spec.GetWatchdogMode()),
		NowayoutPolicy: watchdoginfo.NowayoutPolicy(config.Spec.GetWatchdogNowayoutPolicy()),
		DisarmPolicy:   watchdoginfo.DisarmPolicy(config.Spec.GetWatchdogDisarmPolicy()),
		Generation:     config.Generation,
	}
}

func defaultAgentConfig() AgentConfig {
	return AgentConfig{
		Mode:           watchdoginfo.ModeArmed,
		NowayoutPolicy: watchdoginfo.PolicyWarnAndArm,
		DisarmPolicy:   watchdoginfo.DisarmPolicyBlock,
	}
}

// ApplyConfig pushes a (startup or runtime) configuration into the
// lifecycle and triggers a report so the rollup advances with the new
// generation right away.
func (m *Manager) ApplyConfig(config AgentConfig) {
	if m.lifecycle != nil {
		m.lifecycle.SetAllowWithWarning(config.DisarmPolicy == watchdoginfo.DisarmPolicyAllowWithWarning)
		m.lifecycle.SetDesired(config.Mode)
	}
	m.currentGeneration = config.Generation
	m.triggerReport()
}

// inFlightRemediationGate is the agent-side disarm gate: it lists
// non-terminal StorageBasedRemediation CRs targeting this node. The
// maintenance flag is set right after the gate passes, before the magic
// close, so a remediation arriving in the same millisecond cannot fire.
func (m *Manager) inFlightRemediationGate(ctx context.Context) (bool, []string, error) {
	sbrs := &v1alpha1.StorageBasedRemediationList{}
	if err := m.cfg.Client.List(ctx, sbrs, client.InNamespace(m.cfg.Namespace)); err != nil {
		return false, nil, fmt.Errorf("failed to list StorageBasedRemediation CRs: %w", err)
	}

	blockers := []string{}
	for i := range sbrs.Items {
		sbr := &sbrs.Items[i]
		if sbr.GetDeletionTimestamp() != nil {
			continue
		}
		if _, timedOut := sbr.GetAnnotations()["remediation.medik8s.io/nhc-timed-out"]; timedOut {
			continue
		}
		if sbr.IsConditionTrue(v1alpha1.SBRRemediationConditionSucceeded) ||
			sbr.IsConditionTrue(v1alpha1.SBRRemediationConditionFencingSucceeded) {
			continue
		}
		if !m.sbrTargetsMyNode(sbr) {
			continue
		}
		blockers = append(blockers, client.ObjectKeyFromObject(sbr).String())
	}
	if len(blockers) == 0 {
		return false, nil, nil
	}
	return true, blockers, nil
}

// sbrTargetsMyNode checks whether a StorageBasedRemediation CR targets this
// agent's node: the node-name annotation (NHC multi-template support) or,
// as fallback, the CR name.
func (m *Manager) sbrTargetsMyNode(sbr *v1alpha1.StorageBasedRemediation) bool {
	if nodeName, ok := sbr.GetAnnotations()["remediation.medik8s.io/node-name"]; ok {
		return nodeName == m.cfg.NodeName
	}
	return sbr.GetName() == m.cfg.NodeName
}

// triggerReport requests an immediate report (non-blocking, coalesced).
func (m *Manager) triggerReport() {
	select {
	case m.reportSignal <- struct{}{}:
	default:
	}
}

// currentState derives the NodeState to report.
func (m *Manager) currentState() watchdoginfo.NodeState {
	if m.cfg.DetectOnlyMode {
		// Detect-only agents never arm by design: probe results are
		// informational, disarm requests are no-ops.
		return watchdoginfo.NodeStateUnarmedBlocked
	}
	if m.cfg.UnarmedBlockedByPolicy {
		// The startup arming gate (Refuse policy on a nowayout device)
		// left the node without a watchdog by design.
		return watchdoginfo.NodeStateUnarmedBlocked
	}
	if m.lifecycle != nil {
		return m.lifecycle.State()
	}
	if m.noopDisarm.Load() {
		return watchdoginfo.NodeStateDisarmed
	}
	return watchdoginfo.NodeStateUnknown
}

// currentNowayout returns the nowayout finding to report.
func (m *Manager) currentNowayout() watchdoginfo.NowayoutValue {
	if m.cfg.Device == nil {
		return watchdoginfo.NowayoutUnknown
	}
	return m.cfg.Device.ProbeNowayout(m.prober).Value
}

// currentBlockers returns the disarm blockers (nil when none).
func (m *Manager) currentBlockers() []string {
	if m.lifecycle == nil {
		return nil
	}
	return m.lifecycle.Blockers()
}

// currentDevicePath returns the resolved device path ("" when none).
func (m *Manager) currentDevicePath() string {
	if m.cfg.Device == nil {
		return ""
	}
	return m.cfg.Device.Path()
}

// stateCondition maps the node state to the SBRWatchdogArmed condition.
func stateCondition(state watchdoginfo.NodeState) (corev1.ConditionStatus, string, string) {
	switch state {
	case watchdoginfo.NodeStateArmed:
		return corev1.ConditionTrue, ReasonArmed,
			"agent holds and pets the watchdog; fencing is live"
	case watchdoginfo.NodeStateDisarmed:
		return corev1.ConditionFalse, ReasonDisarmedByConfig,
			"watchdogMode=Disarmed; agent running, detection active, fencing suppressed"
	case watchdoginfo.NodeStateNowayoutHold:
		return corev1.ConditionFalse, ReasonNowayoutHold,
			"armed nowayout watchdog could not be stopped: agent pets it forever, fencing suppressed; NOT a disarm - plan a controlled node reboot"
	case watchdoginfo.NodeStateUnarmedBlocked:
		return corev1.ConditionFalse, ReasonUnarmedBlocked,
			"watchdog not armed by design (nowayout + Refuse policy or detect-only mode); node reports detection results without watchdog fencing"
	default:
		return corev1.ConditionUnknown, ReasonDeviceHeld,
			"watchdog state cannot be determined; treat fencing state as unknown for this node"
	}
}

// deviceAdapter implements watchdoginfo.Device on top of the SBR watchdog.
type deviceAdapter struct {
	device Device
	prober *watchdoginfo.Prober
	policy *watchdoginfo.NowayoutPolicy
}

// Arm (re)opens the device, re-checking the arming policy first: a re-arm
// under a still-refusing policy must not silently open a nowayout device.
func (a *deviceAdapter) Arm() error {
	if a.policy != nil && !a.policy.AllowsArming(a.device.ProbeNowayout(a.prober).Value) {
		return fmt.Errorf("watchdog arming refused by watchdogNowayoutPolicy=%s; set the policy to AllowNowayout to arm anyway", a.policy)
	}
	return a.device.Open()
}

// MagicClose writes 'V' and closes the device (SBR's Close semantics). On a
// nowayout device this "succeeds" while the device keeps running - the
// mandatory post-close verification in the lifecycle handles that.
func (a *deviceAdapter) MagicClose() error {
	return a.device.Close()
}

// Pet feeds the device (hold/fail-safe petting).
func (a *deviceAdapter) Pet() error {
	return a.device.Pet()
}

// PetInterval returns how often the device must be petted.
func (a *deviceAdapter) PetInterval() time.Duration {
	timeout, err := a.device.Timeout()
	if err != nil || timeout <= 0 {
		return 20 * time.Second
	}
	return timeout / 3
}
