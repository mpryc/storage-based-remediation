package apihealth

import (
	"context"
	"crypto/x509"
	"errors"
	"net"
	"syscall"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

const (
	dialOp = "dial"
	tcpNet = "tcp"
)

func statusError(code int32) error {
	return &apierrors.StatusError{ErrStatus: metav1.Status{Code: code}}
}

func TestClassifyDecisionTable(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want Result
	}{
		{"success", nil, Reachable},
		{"not found", apierrors.NewNotFound(schema.GroupResource{Resource: "nodes"}, "n"), Reachable},
		{"429", statusError(429), Reachable},
		{"500", statusError(500), Reachable},
		{"503", statusError(503), Reachable},
		{"unauthorized", apierrors.NewUnauthorized("bad token"), Degraded},
		{"forbidden", apierrors.NewForbidden(schema.GroupResource{Resource: "nodes"}, "n", errors.New("denied")), Degraded},
		{"certificate", x509.UnknownAuthorityError{}, Degraded},
		{"dns", &net.DNSError{Err: "no such host", Name: "api"}, Unavailable},
		{"connection refused", &net.OpError{Op: dialOp, Net: tcpNet, Err: syscall.ECONNREFUSED}, Unavailable},
		{"network deadline", context.DeadlineExceeded, Unavailable},
		{"identity mismatch", ErrIdentityMismatch, IdentityMismatch},
		{"unknown", errors.New("some client error"), Degraded},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Classify(tc.err); got.Result != tc.want {
				t.Fatalf("Classify(%v) = %s (%s), want %s", tc.err, got.Result, got.Reason, tc.want)
			}
		})
	}
}

func TestCheckerStartsCombinedGraceOnlyWhenBothAreBad(t *testing.T) {
	now := time.Unix(1000, 0)
	failure := errors.New("dial tcp: connection refused")
	probe := func(context.Context) error { return failure }
	c := New(probe, time.Second, 60*time.Second)
	c.Now(func() time.Time { return now })

	if status := c.Check(context.Background(), false); status.CombinedOutage || status.APIUnavailableFor != 0 {
		t.Fatalf("API-only loss status = %+v", status)
	}
	now = now.Add(30 * time.Second)
	if status := c.Check(context.Background(), true); status.CombinedOutage ||
		status.APIUnavailableFor != 30*time.Second {
		t.Fatalf("combined grace started too early: %+v", status)
	}
	now = now.Add(59 * time.Second)
	if status := c.Check(context.Background(), true); status.CombinedOutage {
		t.Fatalf("combined grace fired early: %+v", status)
	}
	now = now.Add(time.Second)
	if status := c.Check(context.Background(), true); !status.CombinedOutage ||
		status.CombinedOutageFor != 60*time.Second {
		t.Fatalf("combined grace did not fire: %+v", status)
	}
}

func TestCheckerResetsWhenEitherRecovers(t *testing.T) {
	now := time.Unix(2000, 0)
	var probeErr error = &net.OpError{Op: dialOp, Net: tcpNet, Err: syscall.ECONNREFUSED}
	probe := func(context.Context) error { return probeErr }
	c := New(probe, time.Second, 60*time.Second)
	c.Now(func() time.Time { return now })

	c.Check(context.Background(), true)
	now = now.Add(61 * time.Second)
	if status := c.Check(context.Background(), true); !status.CombinedOutage {
		t.Fatalf("expected combined outage: %+v", status)
	}
	probeErr = nil
	if status := c.Check(context.Background(), true); status.CombinedOutage || status.Result != Reachable {
		t.Fatalf("API recovery did not reset combined outage: %+v", status)
	}
	probeErr = &net.OpError{Op: dialOp, Net: tcpNet, Err: syscall.ECONNREFUSED}
	c.Check(context.Background(), false)
	now = now.Add(61 * time.Second)
	if status := c.Check(context.Background(), false); status.CombinedOutage {
		t.Fatalf("healthy storage did not prevent combined outage: %+v", status)
	}
}

func TestChecker429ResetsUnavailability(t *testing.T) {
	now := time.Unix(3000, 0)
	var probeErr error = &net.OpError{Op: dialOp, Net: tcpNet, Err: syscall.ECONNREFUSED}
	probe := func(context.Context) error { return probeErr }
	c := New(probe, time.Second, 60*time.Second)
	c.Now(func() time.Time { return now })
	c.Check(context.Background(), true)
	now = now.Add(30 * time.Second)
	probeErr = statusError(429)
	status := c.Check(context.Background(), true)
	if status.Result != Reachable || status.CombinedOutage || status.APIUnavailableFor != 0 {
		t.Fatalf("429 status = %+v", status)
	}
}

func TestCheckerIdentityMismatchIsDistinct(t *testing.T) {
	c := New(func(context.Context) error { return ErrIdentityMismatch }, time.Second, time.Minute)
	status := c.Check(context.Background(), true)
	if status.Result != IdentityMismatch || status.CombinedOutage || status.APIUnavailableFor != 0 {
		t.Fatalf("identity mismatch status = %+v", status)
	}
}
