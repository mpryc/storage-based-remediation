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
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/medik8s/common/pkg/watchdoginfo"

	"github.com/medik8s/storage-based-remediation/v5/api/v1alpha1"
)

const testNamespace = "test-namespace"
const testConfigName = "test-sbr-config"

func testScheme(t *testing.T) *runtime.Scheme {
	sch := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(sch); err != nil {
		t.Fatalf("failed to build the scheme: %v", err)
	}
	if err := v1alpha1.AddToScheme(sch); err != nil {
		t.Fatalf("failed to add v1alpha1: %v", err)
	}
	return sch
}

func fakeClient(t *testing.T, objs ...client.Object) client.WithWatch {
	return fake.NewClientBuilder().
		WithScheme(testScheme(t)).
		WithObjects(objs...).
		WithStatusSubresource(&v1alpha1.StorageBasedRemediationConfig{}, &corev1.Node{}).
		Build()
}

func newNode(name string) *corev1.Node {
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}
}

func newConfig(mode v1alpha1.WatchdogModeType, policy v1alpha1.WatchdogNowayoutPolicyType, generation int64) *v1alpha1.StorageBasedRemediationConfig {
	config := &v1alpha1.StorageBasedRemediationConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:       testConfigName,
			Namespace:  testNamespace,
			Generation: generation,
		},
	}
	if mode != "" {
		config.Spec.WatchdogMode = &mode
	}
	if policy != "" {
		config.Spec.WatchdogNowayoutPolicy = &policy
	}
	return config
}

// fakeSafetyDevice is a fixture-backed fake of the watchdog-safety Device
// surface: start/disarm simulate the kernel close semantics against the
// fixture's state attribute (a normal device stops on the magic close, a
// nowayout device keeps running).
type fakeSafetyDevice struct {
	mutex       sync.Mutex
	fixture     *watchdoginfo.Fixture
	deviceName  string
	timeout     time.Duration
	armErr      error
	closeErr    error
	petErr      error
	pets        int
	open        bool
	nowayout    watchdoginfo.NowayoutValue
	failProbing bool
}

func newFakeSafetyDevice(t *testing.T, nowayout watchdoginfo.NowayoutValue, state string) (*fakeSafetyDevice, *watchdoginfo.Fixture) {
	t.Helper()
	f, err := watchdoginfo.NewFixture()
	if err != nil {
		t.Fatalf("failed to create fixture: %v", err)
	}
	t.Cleanup(f.Cleanup)
	nowayoutValue := "0"
	if nowayout == watchdoginfo.NowayoutTrue {
		nowayoutValue = "1"
	}
	if err := f.AddDevice(watchdoginfo.DeviceSpec{
		Name:     "watchdog0",
		Nowayout: nowayoutValue,
		State:    state,
		Identity: "softdog",
		Dev:      "10:130",
		DevNode:  "watchdog0",
	}); err != nil {
		t.Fatalf("failed to add device: %v", err)
	}
	return &fakeSafetyDevice{
		fixture:    f,
		deviceName: "watchdog0",
		// Small timeout so the lifecycle's hold-pet loop (timeout/3)
		// ticks fast enough for tests.
		timeout:  300 * time.Millisecond,
		open:     state == "active",
		nowayout: nowayout,
	}, f
}

func (d *fakeSafetyDevice) Pet() error {
	d.mutex.Lock()
	defer d.mutex.Unlock()
	d.pets++
	return d.petErr
}

func (d *fakeSafetyDevice) Close() error {
	d.mutex.Lock()
	defer d.mutex.Unlock()
	if d.closeErr != nil {
		return d.closeErr
	}
	d.open = false
	if d.nowayout == watchdoginfo.NowayoutTrue {
		return nil // nothing stops a nowayout device
	}
	_ = d.fixture.SetSysfsAttribute(d.deviceName, "state", "inactive")
	return nil
}

func (d *fakeSafetyDevice) Open() error {
	d.mutex.Lock()
	defer d.mutex.Unlock()
	if d.armErr != nil {
		return d.armErr
	}
	d.open = true
	_ = d.fixture.SetSysfsAttribute(d.deviceName, "state", "active")
	return nil
}

// PetsTotal returns the number of pets so far (thread-safe).
func (d *fakeSafetyDevice) PetsTotal() int {
	d.mutex.Lock()
	defer d.mutex.Unlock()
	return d.pets
}

func (d *fakeSafetyDevice) Path() string {
	return d.fixture.DevDir + "/" + "watchdog0"
}

func (d *fakeSafetyDevice) Timeout() (time.Duration, error) {
	return d.timeout, nil
}

func (d *fakeSafetyDevice) ProbeNowayout(prober *watchdoginfo.Prober) watchdoginfo.Nowayout {
	if d.failProbing {
		return watchdoginfo.Nowayout{Value: watchdoginfo.NowayoutUnknown}
	}
	return watchdoginfo.Nowayout{Value: d.nowayout, Device: d.Path()}
}

func TestReadConfig(t *testing.T) {
	ctx := context.Background()

	t.Run("no CR yields the defaults (absent = today)", func(t *testing.T) {
		c := fakeClient(t)
		config := ReadConfig(c, testNamespace, testConfigName)
		if config.Mode != watchdoginfo.ModeArmed ||
			config.NowayoutPolicy != watchdoginfo.PolicyWarnAndArm ||
			config.DisarmPolicy != watchdoginfo.DisarmPolicyBlock ||
			config.Generation != 0 {
			t.Errorf("unexpected defaults: %+v", config)
		}
	})

	t.Run("values are read from the named CR", func(t *testing.T) {
		c := fakeClient(t, newConfig(v1alpha1.WatchdogModeDisarmed, v1alpha1.WatchdogNowayoutPolicyRefuse, 9))
		config := ReadConfig(c, testNamespace, testConfigName)
		if config.Mode != watchdoginfo.ModeDisarmed ||
			config.NowayoutPolicy != watchdoginfo.PolicyRefuse ||
			config.Generation != 9 {
			t.Errorf("unexpected config: %+v", config)
		}
	})

	t.Run("discovery picks the first CR when the name is empty", func(t *testing.T) {
		c := fakeClient(t, newConfig(v1alpha1.WatchdogModeDisarmed, v1alpha1.WatchdogNowayoutPolicyRefuse, 9))
		config := ReadConfig(c, testNamespace, "")
		if config.Mode != watchdoginfo.ModeDisarmed {
			t.Errorf("expected discovery to find the config, got %+v", config)
		}
	})

	t.Run("garbage values normalize to today's behavior", func(t *testing.T) {
		config := newConfig("banana", "banana", 1)
		garbage := v1alpha1.WatchdogDisarmPolicyType("banana")
		config.Spec.WatchdogDisarmPolicy = &garbage
		c := fakeClient(t, config)
		got := ReadConfig(c, testNamespace, testConfigName)
		if got.Mode != watchdoginfo.ModeArmed ||
			got.NowayoutPolicy != watchdoginfo.PolicyWarnAndArm ||
			got.DisarmPolicy != watchdoginfo.DisarmPolicyBlock {
			t.Errorf("garbage should normalize to defaults, got %+v", got)
		}
	})
	_ = ctx
}

func TestInFlightRemediationGate(t *testing.T) {
	ctx := context.Background()

	sbr := func(name, nodeName string, succeeded bool) *v1alpha1.StorageBasedRemediation {
		obj := &v1alpha1.StorageBasedRemediation{ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: testNamespace,
		}}
		if nodeName != "" {
			obj.Annotations = map[string]string{"remediation.medik8s.io/node-name": nodeName}
		}
		if succeeded {
			obj.SetCondition(v1alpha1.SBRRemediationConditionSucceeded, "True", "Succeeded", "done")
		}
		return obj
	}

	newManager := func(t *testing.T, objs ...client.Object) *Manager {
		c := fakeClient(t, objs...)
		return New(Config{
			NodeName: "node-a", Namespace: testNamespace,
			Client: c, Reader: c, Logger: logr.Discard(),
			DetectOnlyMode: true, // no device: reporting-only manager
			StartupConfig:  AgentConfig{},
		})
	}

	t.Run("no CRs means not blocked", func(t *testing.T) {
		m := newManager(t)
		blocked, blockers, err := m.inFlightRemediationGate(ctx)
		if err != nil || blocked || blockers != nil {
			t.Errorf("expected unblocked, got %v %v %v", blocked, blockers, err)
		}
	})

	t.Run("a CR targeting my node blocks", func(t *testing.T) {
		m := newManager(t, sbr("node-a", "node-a", false))
		blocked, blockers, err := m.inFlightRemediationGate(ctx)
		if err != nil || !blocked {
			t.Fatalf("expected blocked, got %v %v", blocked, err)
		}
		if len(blockers) != 1 || blockers[0] != testNamespace+"/node-a" {
			t.Errorf("unexpected blockers %v", blockers)
		}
	})

	t.Run("a CR targeting another node does not block", func(t *testing.T) {
		m := newManager(t, sbr("sbr-b", "node-b", false))
		blocked, _, err := m.inFlightRemediationGate(ctx)
		if err != nil || blocked {
			t.Errorf("expected unblocked, got %v %v", blocked, err)
		}
	})

	t.Run("a succeeded CR does not block", func(t *testing.T) {
		m := newManager(t, sbr("node-a", "node-a", true))
		blocked, _, err := m.inFlightRemediationGate(ctx)
		if err != nil || blocked {
			t.Errorf("expected unblocked, got %v %v", blocked, err)
		}
	})
}

func TestStartupState(t *testing.T) {
	t.Run("mode Disarmed with a stopped device starts disarmed", func(t *testing.T) {
		device, f := newFakeSafetyDevice(t, watchdoginfo.NowayoutFalse, "inactive")
		m := New(Config{
			NodeName: "node-a", Namespace: testNamespace,
			Device: device, Client: fakeClient(t, newNode("node-a")),
			Logger:        logr.Discard(),
			Prober:        f.Prober(),
			StartupConfig: AgentConfig{Mode: watchdoginfo.ModeDisarmed, Generation: 3},
		})
		if m.Lifecycle().State() != watchdoginfo.NodeStateDisarmed {
			t.Errorf("expected disarmed, got %q", m.Lifecycle().State())
		}
		if !m.Lifecycle().MaintenanceMode() {
			t.Error("maintenance must be active from the start")
		}
		if m.FencingAllowed() {
			t.Error("fencing must be suppressed while disarmed")
		}
	})

	t.Run("mode Disarmed with a running nowayout device adopts the hold", func(t *testing.T) {
		device, f := newFakeSafetyDevice(t, watchdoginfo.NowayoutTrue, "active")
		m := New(Config{
			NodeName: "node-a", Namespace: testNamespace,
			Device: device, Client: fakeClient(t, newNode("node-a")),
			Logger:        logr.Discard(),
			Prober:        f.Prober(),
			StartupConfig: AgentConfig{Mode: watchdoginfo.ModeDisarmed, Generation: 3},
		})
		if m.Lifecycle().State() != watchdoginfo.NodeStateNowayoutHold {
			t.Errorf("expected nowayout-hold, got %q", m.Lifecycle().State())
		}
		if !m.Lifecycle().MaintenanceMode() {
			t.Error("hold must suppress fencing")
		}
	})

	t.Run("mode Armed with a refusing policy starts unarmed-blocked", func(t *testing.T) {
		device, f := newFakeSafetyDevice(t, watchdoginfo.NowayoutTrue, "active")
		m := New(Config{
			NodeName: "node-a", Namespace: testNamespace,
			Device: device, Client: fakeClient(t, newNode("node-a")),
			Logger: logr.Discard(),
			Prober: f.Prober(),
			StartupConfig: AgentConfig{
				Mode:           watchdoginfo.ModeArmed,
				NowayoutPolicy: watchdoginfo.PolicyRefuse,
			},
		})
		if m.Lifecycle().State() != watchdoginfo.NodeStateUnarmedBlocked {
			t.Errorf("expected unarmed-blocked (nothing armed, detection-only), got %q", m.Lifecycle().State())
		}
		if m.Lifecycle().MaintenanceMode() {
			t.Error("unarmed-blocked is not maintenance")
		}
	})

	t.Run("a policy-refused gate without a device reports unarmed-blocked", func(t *testing.T) {
		c := fakeClient(t, newNode("node-a"))
		m := New(Config{
			NodeName: "node-a", Namespace: testNamespace,
			Client: c, Reader: c, Logger: logr.Discard(),
			UnarmedBlockedByPolicy: true,
			StartupConfig:          AgentConfig{Mode: watchdoginfo.ModeArmed},
		})
		if m.currentState() != watchdoginfo.NodeStateUnarmedBlocked {
			t.Errorf("expected unarmed-blocked, got %q", m.currentState())
		}
	})

	t.Run("mode Armed with an allowing policy starts armed", func(t *testing.T) {
		device, f := newFakeSafetyDevice(t, watchdoginfo.NowayoutFalse, "active")
		m := New(Config{
			NodeName: "node-a", Namespace: testNamespace,
			Device: device, Client: fakeClient(t, newNode("node-a")),
			Logger:        logr.Discard(),
			Prober:        f.Prober(),
			StartupConfig: AgentConfig{Mode: watchdoginfo.ModeArmed},
		})
		if m.Lifecycle().State() != watchdoginfo.NodeStateArmed {
			t.Errorf("expected armed, got %q", m.Lifecycle().State())
		}
		if !m.FencingAllowed() {
			t.Error("fencing must be live while armed")
		}
	})

	t.Run("detect-only agents report unarmed-by-design and never fence", func(t *testing.T) {
		c := fakeClient(t, newNode("node-a"))
		m := New(Config{
			NodeName: "node-a", Namespace: testNamespace,
			Client: c, Reader: c, Logger: logr.Discard(),
			DetectOnlyMode: true,
			StartupConfig:  AgentConfig{Mode: watchdoginfo.ModeDisarmed},
		})
		if m.currentState() != watchdoginfo.NodeStateUnarmedBlocked {
			t.Errorf("detect-only must report unarmed-by-design, got %q", m.currentState())
		}
		if m.FencingAllowed() {
			t.Error("detect-only agents never fence")
		}
	})
}

func TestLifecycleDisarmAndReArm(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	device, f := newFakeSafetyDevice(t, watchdoginfo.NowayoutFalse, "active")
	c := fakeClient(t, newNode("node-a"))
	m := New(Config{
		NodeName: "node-a", Namespace: testNamespace,
		Device: device, Client: c, Reader: c, Logger: logr.Discard(),
		Prober:        f.Prober(),
		StartupConfig: AgentConfig{Mode: watchdoginfo.ModeArmed, Generation: 5},
	})
	go func() { _ = m.Lifecycle().Run(ctx) }()

	if m.Lifecycle().State() != watchdoginfo.NodeStateArmed {
		t.Fatalf("expected armed, got %q", m.Lifecycle().State())
	}

	// Disarm: the fixture device actually stops (positive evidence).
	m.Lifecycle().SetDesired(watchdoginfo.ModeDisarmed)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && m.Lifecycle().State() != watchdoginfo.NodeStateDisarmed {
		time.Sleep(10 * time.Millisecond)
	}
	if m.Lifecycle().State() != watchdoginfo.NodeStateDisarmed {
		t.Fatalf("expected disarmed, got %q", m.Lifecycle().State())
	}
	if f.Prober().VerifyDisarmed(device.Path()) != watchdoginfo.DisarmVerified {
		t.Error("expected the device verified stopped")
	}
	if m.FencingAllowed() {
		t.Error("fencing must be suppressed while disarmed")
	}

	// Re-arm restores the trigger.
	m.Lifecycle().SetDesired(watchdoginfo.ModeArmed)
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && m.Lifecycle().State() != watchdoginfo.NodeStateArmed {
		time.Sleep(10 * time.Millisecond)
	}
	if m.Lifecycle().State() != watchdoginfo.NodeStateArmed {
		t.Fatalf("expected re-armed, got %q", m.Lifecycle().State())
	}
	if !m.FencingAllowed() {
		t.Error("fencing must be restored after re-arm")
	}
}

func TestLifecycleNowayoutHold(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	device, f := newFakeSafetyDevice(t, watchdoginfo.NowayoutTrue, "active")
	c := fakeClient(t, newNode("node-a"))
	m := New(Config{
		NodeName: "node-a", Namespace: testNamespace,
		Device: device, Client: c, Reader: c, Logger: logr.Discard(),
		Prober:        f.Prober(),
		StartupConfig: AgentConfig{Mode: watchdoginfo.ModeArmed, Generation: 5},
	})
	go func() { _ = m.Lifecycle().Run(ctx) }()

	m.Lifecycle().SetDesired(watchdoginfo.ModeDisarmed)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && m.Lifecycle().State() != watchdoginfo.NodeStateNowayoutHold {
		time.Sleep(10 * time.Millisecond)
	}
	if m.Lifecycle().State() != watchdoginfo.NodeStateNowayoutHold {
		t.Fatalf("expected nowayout-hold, got %q", m.Lifecycle().State())
	}
	// The device could not be stopped and the lifecycle pets it forever.
	if f.Prober().VerifyDisarmed(device.Path()) != watchdoginfo.DisarmStillActive {
		t.Error("the nowayout device must still be running")
	}
	// Pets accumulate on the hold loop's ticker (timeout/3).
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && device.PetsTotal() == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if device.PetsTotal() == 0 {
		t.Error("expected hold petting")
	}
}

func TestReportWritesNodeTruth(t *testing.T) {
	device, f := newFakeSafetyDevice(t, watchdoginfo.NowayoutTrue, "active")
	node := newNode("node-a")
	c := fakeClient(t, node)
	recorder := record.NewFakeRecorder(16)

	m := New(Config{
		NodeName: "node-a", Namespace: testNamespace,
		Device: device, Client: c, Reader: c,
		Recorder: recorder, Logger: logr.Discard(),
		Prober:        f.Prober(),
		StartupConfig: AgentConfig{Mode: watchdoginfo.ModeArmed, Generation: 42},
	})

	if err := m.report(context.Background()); err != nil {
		t.Fatalf("report failed: %v", err)
	}

	updated := &corev1.Node{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: "node-a"}, updated); err != nil {
		t.Fatalf("failed to get the node: %v", err)
	}
	annotations := updated.Annotations
	if annotations[WatchdogStateAnnotation] != "armed" ||
		annotations[WatchdogNowayoutAnnotation] != "true" ||
		annotations[WatchdogObservedGenerationAnnotation] != "42" ||
		annotations[WatchdogReportTimeAnnotation] == "" ||
		annotations[WatchdogDeviceAnnotation] == "" {
		t.Errorf("unexpected annotations: %v", annotations)
	}

	found := false
	for i := range updated.Status.Conditions {
		cond := &updated.Status.Conditions[i]
		if cond.Type == SBRWatchdogArmedConditionType {
			found = true
			if cond.Status != corev1.ConditionTrue || cond.Reason != ReasonArmed {
				t.Errorf("unexpected condition %s/%s", cond.Status, cond.Reason)
			}
		}
	}
	if !found {
		t.Error("expected the SBRWatchdogArmed condition")
	}

	select {
	case event := <-recorder.Events:
		if !strings.Contains(event, EventReasonWatchdogNowayoutDetected) {
			t.Errorf("expected a nowayout event, got %q", event)
		}
	default:
		t.Error("expected a nowayout-detected event")
	}

	// No duplicate event for the same generation.
	if err := m.report(context.Background()); err != nil {
		t.Fatalf("report failed: %v", err)
	}
	select {
	case event := <-recorder.Events:
		t.Errorf("unexpected duplicate event: %q", event)
	default:
	}
}

func TestReconcileAppliesConfig(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	device, f := newFakeSafetyDevice(t, watchdoginfo.NowayoutFalse, "active")
	node := newNode("node-a")
	config := newConfig(v1alpha1.WatchdogModeDisarmed, v1alpha1.WatchdogNowayoutPolicyWarnAndArm, 7)
	c := fakeClient(t, node, config)

	m := New(Config{
		NodeName: "node-a", Namespace: testNamespace, ConfigName: testConfigName,
		Device: device, Client: c, Reader: c, Logger: logr.Discard(),
		Prober:        f.Prober(),
		StartupConfig: AgentConfig{Mode: watchdoginfo.ModeArmed},
	})
	go func() { _ = m.Lifecycle().Run(ctx) }()

	if _, err := m.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{
		Namespace: testNamespace, Name: testConfigName,
	}}); err != nil {
		t.Fatalf("reconcile failed: %v", err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && m.Lifecycle().State() != watchdoginfo.NodeStateDisarmed {
		time.Sleep(10 * time.Millisecond)
	}
	if m.Lifecycle().State() != watchdoginfo.NodeStateDisarmed {
		t.Fatalf("expected disarmed after reconcile, got %q", m.Lifecycle().State())
	}

	if err := m.report(ctx); err != nil {
		t.Fatalf("report failed: %v", err)
	}
	updated := &corev1.Node{}
	if err := c.Get(ctx, types.NamespacedName{Name: "node-a"}, updated); err != nil {
		t.Fatalf("failed to get the node: %v", err)
	}
	if updated.Annotations[WatchdogObservedGenerationAnnotation] != "7" {
		t.Errorf("expected generation 7 echoed, got %q",
			updated.Annotations[WatchdogObservedGenerationAnnotation])
	}
	if updated.Annotations[WatchdogStateAnnotation] != "disarmed" {
		t.Errorf("expected state disarmed, got %q", updated.Annotations[WatchdogStateAnnotation])
	}
}

func TestParseNodeReport(t *testing.T) {
	reportTime := time.Now().UTC().Truncate(time.Second)

	t.Run("full report", func(t *testing.T) {
		node := newNode("node-a")
		node.Annotations = map[string]string{
			WatchdogStateAnnotation:              "nowayout-hold",
			WatchdogNowayoutAnnotation:           "true",
			WatchdogObservedGenerationAnnotation: "11",
			WatchdogReportTimeAnnotation:         reportTime.Format(time.RFC3339),
			WatchdogDisarmBlockedByAnnotation:    "StorageBasedRemediation/x",
			WatchdogDeviceAnnotation:             "/dev/watchdog0",
		}
		report, ok := ParseNodeReport(node)
		if !ok {
			t.Fatal("expected a report")
		}
		if report.NodeName != "node-a" ||
			report.State != watchdoginfo.NodeStateNowayoutHold ||
			report.Nowayout != watchdoginfo.NowayoutTrue ||
			report.ObservedGeneration != 11 ||
			len(report.DisarmBlockedBy) != 1 {
			t.Errorf("unexpected report: %+v", report)
		}
	})

	t.Run("missing state annotation carries no report", func(t *testing.T) {
		if _, ok := ParseNodeReport(newNode("node-a")); ok {
			t.Error("nodes without the state annotation carry no report")
		}
	})

	t.Run("garbage values normalize safely", func(t *testing.T) {
		node := newNode("node-a")
		node.Annotations = map[string]string{
			WatchdogStateAnnotation:      "armed",
			WatchdogNowayoutAnnotation:   "banana",
			WatchdogReportTimeAnnotation: "not-a-time",
		}
		report, ok := ParseNodeReport(node)
		if !ok {
			t.Fatal("expected a report")
		}
		if report.Nowayout != watchdoginfo.NowayoutUnknown {
			t.Errorf("garbage nowayout must normalize to unknown, got %q", report.Nowayout)
		}
		if !report.LastReportTime.IsZero() {
			t.Error("garbage time must stay zero (stale)")
		}
	})
}
