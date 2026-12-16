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

package watchdogsafety

import (
	"context"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	"github.com/medik8s/common/pkg/watchdoginfo"

	"github.com/medik8s/storage-based-remediation/v5/api/v1alpha1"
)

// report writes the per-node watchdog truth: node annotations (machine
// record), the SBRWatchdogArmed node condition (human/console summary) and
// metrics. Events are emitted on state transitions only.
func (m *Manager) report(ctx context.Context) error {
	state := m.currentState()
	nowayout := m.currentNowayout()
	blockers := m.currentBlockers()
	device := m.currentDevicePath()

	node := &corev1.Node{}
	if err := m.reader().Get(ctx, types.NamespacedName{Name: m.cfg.NodeName}, node); err != nil {
		return err
	}

	annotationsBase := node.DeepCopy()
	if node.Annotations == nil {
		node.Annotations = map[string]string{}
	}
	node.Annotations[WatchdogStateAnnotation] = state.String()
	node.Annotations[WatchdogNowayoutAnnotation] = nowayout.String()
	node.Annotations[WatchdogObservedGenerationAnnotation] = strconv.FormatInt(m.currentGeneration, 10)
	node.Annotations[WatchdogReportTimeAnnotation] = time.Now().UTC().Format(time.RFC3339)
	if len(blockers) > 0 {
		node.Annotations[WatchdogDisarmBlockedByAnnotation] = strings.Join(blockers, ",")
	} else {
		delete(node.Annotations, WatchdogDisarmBlockedByAnnotation)
	}
	node.Annotations[WatchdogDeviceAnnotation] = device

	if err := m.cfg.Client.Patch(ctx, node, client.MergeFrom(annotationsBase)); err != nil {
		return err
	}

	// The condition lives on the status subresource (separate patch).
	condStatus, reason, message := stateCondition(state)
	statusBase := node.DeepCopy()
	m.setNodeCondition(node, condStatus, reason, message)
	if err := m.cfg.Client.Status().Patch(ctx, node, client.MergeFrom(statusBase)); err != nil {
		// Annotation-only reporting must survive a condition patch
		// failure; log and continue so metrics/events still update.
		m.log.Error(err, "failed to update the SBRWatchdogArmed node condition")
	}

	m.updateMetrics(state, nowayout, device)
	m.emitEvents(state, nowayout)
	return nil
}

// reader returns the cache-bypassing reader when available (reports also
// work during manager shutdown).
func (m *Manager) reader() client.Reader {
	if m.cfg.Reader != nil {
		return m.cfg.Reader
	}
	return m.cfg.Client
}

// setNodeCondition sets or updates the SBRWatchdogArmed condition in place.
func (m *Manager) setNodeCondition(node *corev1.Node, status corev1.ConditionStatus, reason, message string) {
	now := metav1.NewTime(time.Now().UTC())
	for i := range node.Status.Conditions {
		if node.Status.Conditions[i].Type == SBRWatchdogArmedConditionType {
			cond := &node.Status.Conditions[i]
			if cond.Status != status {
				cond.LastTransitionTime = now
			}
			cond.Status = status
			cond.Reason = reason
			cond.Message = message
			cond.LastHeartbeatTime = now
			return
		}
	}
	node.Status.Conditions = append(node.Status.Conditions, corev1.NodeCondition{
		Type:               SBRWatchdogArmedConditionType,
		Status:             status,
		Reason:             reason,
		Message:            message,
		LastTransitionTime: now,
		LastHeartbeatTime:  now,
	})
}

// updateMetrics keeps the agent gauges coherent with the reported state.
func (m *Manager) updateMetrics(state watchdoginfo.NodeState, nowayout watchdoginfo.NowayoutValue, device string) {
	nodeName := m.cfg.NodeName

	nowayoutValue := 1.0
	if nowayout == watchdoginfo.NowayoutFalse {
		nowayoutValue = 0.0
	}
	nowayoutMetric.WithLabelValues(device).Set(nowayoutValue)

	armedMetric.WithLabelValues(nodeName).Set(boolToFloat(state == watchdoginfo.NodeStateArmed))
	nowayoutHoldMetric.WithLabelValues(nodeName).Set(boolToFloat(state == watchdoginfo.NodeStateNowayoutHold))
	disarmActive := state == watchdoginfo.NodeStateDisarmed ||
		state == watchdoginfo.NodeStateNowayoutHold ||
		state == watchdoginfo.NodeStateUnknown
	disarmActiveMetric.WithLabelValues(nodeName).Set(boolToFloat(disarmActive))
}

func boolToFloat(b bool) float64 {
	if b {
		return 1.0
	}
	return 0.0
}

// emitEvents fires events on state transitions and notable findings so
// transitions leave an audit trail visible on the node.
func (m *Manager) emitEvents(state watchdoginfo.NodeState, nowayout watchdoginfo.NowayoutValue) {
	if m.cfg.Recorder == nil {
		return
	}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: m.cfg.NodeName}}

	if state != m.lastState {
		switch state {
		case watchdoginfo.NodeStateDisarmed:
			m.cfg.Recorder.Eventf(node, corev1.EventTypeNormal, EventReasonWatchdogDisarmed,
				"watchdog disarmed by config (watchdogMode=Disarmed); detection stays on, fencing suppressed")
		case watchdoginfo.NodeStateArmed:
			if m.lastState != "" {
				m.cfg.Recorder.Eventf(node, corev1.EventTypeNormal, EventReasonWatchdogArmed,
					"watchdog re-armed; fencing restored")
			}
		case watchdoginfo.NodeStateNowayoutHold:
			m.cfg.Recorder.Eventf(node, corev1.EventTypeWarning, EventReasonWatchdogDisarmed,
				"disarm entered nowayout-hold: the watchdog could not be stopped, petting it forever and fencing is suppressed; plan a controlled node reboot")
		}
		if blockers := m.currentBlockers(); len(blockers) > 0 {
			m.cfg.Recorder.Eventf(node, corev1.EventTypeWarning, EventReasonWatchdogDisarmBlocked,
				"disarm deferred by in-flight remediation: %s", strings.Join(blockers, ", "))
		}
		m.lastState = state
	}

	// The nowayout finding is evented once per generation.
	if nowayout == watchdoginfo.NowayoutTrue && m.lastReportedGen != m.currentGeneration {
		m.cfg.Recorder.Eventf(node, corev1.EventTypeWarning, EventReasonWatchdogNowayoutDetected,
			"nowayout=1 on %s: the watchdog can never be stopped once started; arming follows watchdogNowayoutPolicy - set AllowNowayout to arm anyway",
			m.currentDevicePath())
	}
	m.lastReportedGen = m.currentGeneration
}

// SetRecorder wires the event recorder (called once the controller manager
// exists; reports before that simply skip events).
func (m *Manager) SetRecorder(recorder record.EventRecorder) {
	m.cfg.Recorder = recorder
}

// Run starts the lifecycle owner (when attached) and the periodic reporter
// and blocks until ctx is done. Register it with the agent's manager.
func (m *Manager) Run(ctx context.Context) error {
	if m.lifecycle != nil {
		go func() {
			_ = m.lifecycle.Run(ctx)
		}()
	}

	if err := m.report(ctx); err != nil {
		m.log.Error(err, "initial watchdog safety report failed")
	}

	ticker := time.NewTicker(ReportInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			if err := m.report(shutdownCtx); err != nil {
				m.log.Error(err, "final watchdog safety report failed")
			}
			cancel()
			return nil
		case <-ticker.C:
			if err := m.report(ctx); err != nil {
				m.log.Error(err, "periodic watchdog safety report failed")
			}
		case <-m.reportSignal:
			if err := m.report(ctx); err != nil {
				m.log.Error(err, "triggered watchdog safety report failed")
			}
		}
	}
}

// Reconcile implements reconcile.Reconciler for the config-CR watch: on
// every config change the agent applies the new mode/policy/disarm policy
// and re-reports with the new generation. This is the live-disarm
// propagation path - no DaemonSet roll, no pod restart.
func (m *Manager) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	if req.Namespace != m.cfg.Namespace {
		return ctrl.Result{}, nil
	}

	config := ReadConfig(m.reader(), m.cfg.Namespace, req.Name)
	m.ApplyConfig(config)

	if err := m.report(ctx); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

// SetupWithManager registers the config-CR watch and the reporter runnable
// with the agent's manager.
//
// RBAC (additive, agent-side): the node condition requires the nodes/status
// subresource - the agent role already grants it (SBRStorageUnhealthy
// precedent).
//
//+kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch;patch
//+kubebuilder:rbac:groups="",resources=nodes/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=storage-based-remediation.medik8s.io,resources=storagebasedremediationconfigs,verbs=get;list;watch
//+kubebuilder:rbac:groups=storage-based-remediation.medik8s.io,resources=storagebasedremediations,verbs=get;list;watch

func (m *Manager) SetupWithManager(mgr manager.Manager) error {
	if err := ctrl.NewControllerManagedBy(mgr).
		Named("watchdog-safety-config").
		For(&v1alpha1.StorageBasedRemediationConfig{}).
		Complete(m); err != nil {
		return err
	}
	return mgr.Add(manager.RunnableFunc(m.Run))
}

// ParseNodeReport extracts the agent-written watchdog report from a node's
// annotations (the operator-side aggregation input). Nodes without the
// state annotation carry no report: absence is never mistaken for stale
// data of an agent that exists, and a cluster without reports can never
// aggregate to success.
func ParseNodeReport(node *corev1.Node) (watchdoginfo.NodeReport, bool) {
	report := watchdoginfo.NodeReport{NodeName: node.Name}
	annotations := node.GetAnnotations()
	if annotations == nil {
		return report, false
	}

	state, ok := annotations[WatchdogStateAnnotation]
	if !ok {
		return report, false
	}
	report.State = watchdoginfo.NodeState(state)
	report.Nowayout = watchdoginfo.NowayoutValue(annotations[WatchdogNowayoutAnnotation])
	switch report.Nowayout {
	case watchdoginfo.NowayoutTrue, watchdoginfo.NowayoutFalse:
	default:
		report.Nowayout = watchdoginfo.NowayoutUnknown
	}

	report.ObservedGeneration, _ = strconv.ParseInt(annotations[WatchdogObservedGenerationAnnotation], 10, 64)

	if reportTime := annotations[WatchdogReportTimeAnnotation]; reportTime != "" {
		if parsed, err := time.Parse(time.RFC3339, reportTime); err == nil {
			report.LastReportTime = parsed
		}
	}

	if blockedBy := annotations[WatchdogDisarmBlockedByAnnotation]; blockedBy != "" {
		report.DisarmBlockedBy = strings.Split(blockedBy, ",")
	}

	return report, true
}

// HasWatchdogReportNodeAnnotation reports whether the node carries the
// agent-written watchdog state annotation.
func HasWatchdogReportNodeAnnotation(node *corev1.Node) bool {
	if node == nil || node.Annotations == nil {
		return false
	}
	_, ok := node.Annotations[WatchdogStateAnnotation]
	return ok
}
