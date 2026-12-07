package blockpernode

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/uuid"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/medik8s/storage-based-remediation/v5/internal/sbdprotocol"
)

// agentStorageOrder is the writerless ordering record published by the local
// agent. Issue #198 removes the startup writer registration from storage-order;
// the watcher uses the failure revision/sequence and the process identity in
// the heartbeat instead. The agent keeps updating this record together with
// the Node condition.
type agentStorageOrder struct {
	FailureRevision   string               `json:"failureRevision,omitempty"`
	FailureProducer   sbdprotocol.Producer `json:"failureProducer"`
	FailureSequence   uint64               `json:"failureSequence,omitempty"`
	CompletedProducer sbdprotocol.Producer `json:"completedProducer"`
	CompletedSequence uint64               `json:"completedSequence,omitempty"`
}

// AgentObservationWriter publishes the local agent's SBRStorageUnhealthy
// condition and ordering record. It only ever touches its own Node and only
// writes True or False, never Unknown.
//
// It intentionally does not register a storage-order writer or read the
// heartbeat-assignment: the agent can be unable to reach the API while it is
// still probing, and the watcher must keep working in that case (#198).
type AgentObservationWriter struct {
	Client      client.Client
	NodeName    string
	Producer    sbdprotocol.Producer
	MaxFailures int
	Interval    time.Duration
	Log         logr.Logger

	// Now supplies the transition timestamp. Tests replace it.
	Now func() time.Time
	// Jitter returns a delay in [0, max] for a new failure transition.
	// Tests replace it with a zero delay.
	Jitter func(max time.Duration) time.Duration
	// RebootCommitted reports that this boot has already committed to a
	// reboot. When true, the writer never clears the condition in this boot.
	RebootCommitted func() bool

	jitteredRevision    string
	pendingRevision     string
	pendingSequence     uint64
	recoveryRevision    string
	recoveryCompleted   uint64
	recoverySubmitted   uint64
	recoveryBaselineSet bool
}

func NewAgentObservationWriter(
	c client.Client,
	nodeName string,
	producer sbdprotocol.Producer,
	maxFailures int,
	interval time.Duration,
	log logr.Logger,
) (*AgentObservationWriter, error) {
	if c == nil {
		return nil, fmt.Errorf("agent observation client is nil")
	}
	if nodeName == "" {
		return nil, fmt.Errorf("agent observation node name is empty")
	}
	if !producer.Valid() {
		return nil, fmt.Errorf("agent observation producer identity is incomplete")
	}
	if maxFailures < 1 {
		return nil, fmt.Errorf("agent observation maxConsecutiveFailures must be at least one")
	}
	if interval <= 0 {
		return nil, fmt.Errorf("agent observation interval must be positive")
	}
	return &AgentObservationWriter{
		Client: c, NodeName: nodeName, Producer: producer,
		MaxFailures: maxFailures, Interval: interval, Log: log,
		Now: time.Now,
		Jitter: func(max time.Duration) time.Duration {
			if max <= 0 {
				return 0
			}
			return time.Duration(rand.Int63n(int64(max)))
		},
	}, nil
}

// Publish reads the live own Node, checks the current ordering record, and
// applies the condition and the ordering data in one conditional update. It
// retries a bounded number of times when the Node version changed between the
// read and the patch.
func (w *AgentObservationWriter) Publish(ctx context.Context, status func() ProbeStatus) error {
	var lastConflict error
	for attempt := 0; attempt < 3; attempt++ {
		node, err := w.ownNode(ctx)
		if err != nil {
			return err
		}
		order := readAgentStorageOrder(node)
		// Sample the probe after reading the Node so the recovery baseline
		// cannot miss a completion that happened before the revision read.
		observation, jitter, err := w.observation(node, order, status())
		if err != nil {
			return err
		}
		if observation == nil {
			return nil
		}
		if jitter > 0 {
			if err := sleepContext(ctx, jitter); err != nil {
				return err
			}
		}
		if err := w.patch(ctx, node, order, *observation); err != nil {
			if apierrors.IsConflict(err) {
				lastConflict = err
				continue
			}
			return err
		}
		if !observation.Unhealthy {
			w.resetJitter()
			w.resetRecovery()
		}
		return nil
	}
	return fmt.Errorf("update storage condition for %s: %w", w.NodeName, lastConflict)
}

func (w *AgentObservationWriter) ownNode(ctx context.Context) (*corev1.Node, error) {
	node := &corev1.Node{}
	if err := w.Client.Get(ctx, client.ObjectKey{Name: w.NodeName}, node); err != nil {
		return nil, err
	}
	if node.Name != w.NodeName {
		return nil, fmt.Errorf("read Node %q while publishing for %q", node.Name, w.NodeName)
	}
	return node, nil
}

func (w *AgentObservationWriter) patch(
	ctx context.Context,
	node *corev1.Node,
	order agentStorageOrder,
	observation AgentStorageObservation,
) error {
	status, reason := corev1.ConditionFalse, "Recovered"
	next := order
	if observation.Unhealthy {
		status, reason = corev1.ConditionTrue, "StorageProbeFailed"
		if order.FailureProducer != w.Producer || observation.Sequence > order.FailureSequence {
			next.FailureRevision = observation.Revision
			next.FailureProducer = w.Producer
			next.FailureSequence = observation.Sequence
		}
	} else {
		next.CompletedProducer = w.Producer
		next.CompletedSequence = observation.Sequence
	}
	orderValue, err := json.Marshal(next)
	if err != nil {
		return err
	}
	observationValue, err := json.Marshal(observation)
	if err != nil {
		return err
	}
	if old := Condition(node); old != nil && old.Status == status &&
		node.Annotations[StorageOrderAnnotation] == string(orderValue) &&
		AgentObservation(node) == string(observationValue) {
		return nil
	}
	return patchStorageState(ctx, w.Client, node, status, reason,
		"Local storage probe for "+node.Name, w.Now(), map[string]string{
			StorageOrderAnnotation:     string(orderValue),
			AgentObservationAnnotation: string(observationValue),
		})
}

func readAgentStorageOrder(node *corev1.Node) agentStorageOrder {
	var order agentStorageOrder
	if node == nil || node.Annotations[StorageOrderAnnotation] == "" {
		return order
	}
	_ = json.Unmarshal([]byte(node.Annotations[StorageOrderAnnotation]), &order)
	return order
}

func (w *AgentObservationWriter) observation(
	node *corev1.Node,
	order agentStorageOrder,
	status ProbeStatus,
) (*AgentStorageObservation, time.Duration, error) {
	if status.Failures >= w.MaxFailures {
		return w.failureObservation(order, status)
	}
	return w.recoveryObservation(node, order, status)
}

func (w *AgentObservationWriter) failureObservation(
	order agentStorageOrder,
	status ProbeStatus,
) (*AgentStorageObservation, time.Duration, error) {
	sequence := status.Submitted
	if sequence == 0 {
		// No probe submission exists yet. A failure count without a
		// submission cannot be ordered against watcher observations.
		return nil, 0, nil
	}
	if order.FailureProducer == w.Producer && sequence < order.FailureSequence {
		return nil, 0, nil
	}
	w.resetRecovery()
	revision := order.FailureRevision
	newFailure := order.FailureProducer != w.Producer || sequence > order.FailureSequence
	var jitter time.Duration
	if newFailure {
		if w.pendingRevision == "" || w.pendingSequence != sequence {
			w.pendingRevision = uuid.NewString()
			w.pendingSequence = sequence
		}
		revision = w.pendingRevision
		if w.jitteredRevision != revision {
			w.jitteredRevision = revision
			if w.Jitter != nil {
				jitter = w.Jitter(w.Interval)
			}
		}
	} else {
		w.pendingRevision = ""
		w.pendingSequence = 0
	}
	if revision == "" {
		return nil, 0, fmt.Errorf("failure revision is missing for %s", w.NodeName)
	}
	return &AgentStorageObservation{
		Revision: revision, Unhealthy: true, Sequence: sequence,
	}, jitter, nil
}

func (w *AgentObservationWriter) recoveryObservation(
	node *corev1.Node,
	order agentStorageOrder,
	status ProbeStatus,
) (*AgentStorageObservation, time.Duration, error) {
	if w.RebootCommitted != nil && w.RebootCommitted() {
		w.resetRecovery()
		return nil, 0, nil
	}
	condition := Condition(node)
	if order.FailureRevision == "" || condition == nil || condition.Status != corev1.ConditionTrue {
		w.resetRecovery()
		return nil, 0, nil
	}
	if status.Completed == 0 {
		return nil, 0, nil
	}
	// Read the current failure revision and wait for a completion observed
	// after that read. The baseline is the status sampled before this
	// publication cycle; a later tick with a greater completion proves a new
	// successful probe after the revision was read.
	if !w.recoveryBaselineSet || w.recoveryRevision != order.FailureRevision {
		w.recoveryRevision = order.FailureRevision
		w.recoveryCompleted = status.Completed
		w.recoverySubmitted = status.Submitted
		w.recoveryBaselineSet = true
		return nil, 0, nil
	}
	// The baseline submission may still have been in flight when the
	// revision was read. Only a completion of a later submission proves a
	// probe that started after the decision.
	if status.Completed <= w.recoveryCompleted || status.Completed <= w.recoverySubmitted {
		return nil, 0, nil
	}
	if order.FailureProducer == w.Producer && status.Completed <= order.FailureSequence {
		return nil, 0, nil
	}
	revision := order.FailureRevision
	return &AgentStorageObservation{
		Revision: revision, Unhealthy: false, Sequence: status.Completed,
	}, 0, nil
}

func (w *AgentObservationWriter) resetRecovery() {
	w.recoveryRevision = ""
	w.recoveryCompleted = 0
	w.recoverySubmitted = 0
	w.recoveryBaselineSet = false
}

// resetJitter allows a later failure transition to be jittered again.
func (w *AgentObservationWriter) resetJitter() {
	w.jitteredRevision = ""
	w.pendingRevision = ""
	w.pendingSequence = 0
}

func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
