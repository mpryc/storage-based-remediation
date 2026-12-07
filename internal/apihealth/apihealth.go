// Package apihealth classifies a live authenticated API request for the
// BlockPerNode autonomous-reset decision.
//
// A cached informer result is never sufficient: the caller must pass a probe
// that performs a live request. 429 and 5xx responses prove the endpoint is
// reachable; they do not authorize a reset. Credential, certificate and
// authorization failures are degradation, not a combined-outage trigger.
// Connection failures, DNS failures and network deadlines are unavailability.
package apihealth

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"sync"
	"syscall"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

// Result is the classification of one live API check.
type Result string

const (
	Reachable        Result = "Reachable"
	Unavailable      Result = "Unavailable"
	Degraded         Result = "Degraded"
	IdentityMismatch Result = "IdentityMismatch"
)

// ErrIdentityMismatch is returned by a probe when the API response does not
// describe the Node this process owns (name reuse or replaced UID).
var ErrIdentityMismatch = errors.New("api identity mismatch")

// Classification explains one live API result.
type Classification struct {
	Result Result
	Reason string
}

// Classify maps a live request error to the design's decision table.
func Classify(err error) Classification {
	if err == nil {
		return Classification{Result: Reachable, Reason: "live request succeeded"}
	}
	if errors.Is(err, ErrIdentityMismatch) {
		return Classification{Result: IdentityMismatch, Reason: "Node identity mismatch"}
	}
	if apierrors.IsNotFound(err) {
		return Classification{Result: Reachable, Reason: "empty result is a live response"}
	}
	if apierrors.IsTooManyRequests(err) {
		return Classification{Result: Reachable, Reason: "429 endpoint reachable; cannot authorize"}
	}
	var status apierrors.APIStatus
	if errors.As(err, &status) && status.Status().Code >= 500 {
		return Classification{
			Result: Reachable,
			Reason: fmt.Sprintf("%d endpoint reachable; cannot authorize", status.Status().Code),
		}
	}
	if apierrors.IsUnauthorized(err) || apierrors.IsForbidden(err) {
		return Classification{Result: Degraded, Reason: "authentication or authorization failure"}
	}
	var certInvalid x509.CertificateInvalidError
	var unknownAuthority x509.UnknownAuthorityError
	var verifyError *tls.CertificateVerificationError
	if errors.As(err, &certInvalid) || errors.As(err, &unknownAuthority) || errors.As(err, &verifyError) {
		return Classification{Result: Degraded, Reason: "certificate validation failure"}
	}
	var dnsError *net.DNSError
	if errors.As(err, &dnsError) {
		return Classification{Result: Unavailable, Reason: "DNS resolution failure"}
	}
	var urlError *url.Error
	if errors.As(err, &urlError) {
		return classifyTransport(urlError.Err)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return Classification{Result: Unavailable, Reason: "network deadline"}
	}
	var netError net.Error
	if errors.As(err, &netError) && netError.Timeout() {
		return Classification{Result: Unavailable, Reason: "network timeout"}
	}
	if errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EHOSTUNREACH) || errors.Is(err, syscall.ENETUNREACH) {
		return Classification{Result: Unavailable, Reason: "transport failure"}
	}
	// Do not treat an unknown error as API unavailability: only a transport
	// or DNS failure authorizes the combined-outage path.
	message := strings.ToLower(err.Error())
	switch {
	case strings.Contains(message, "no such host"), strings.Contains(message, "connection refused"),
		strings.Contains(message, "network is unreachable"), strings.Contains(message, "i/o timeout"):
		return Classification{Result: Unavailable, Reason: "transport failure"}
	case strings.Contains(message, "x509:"), strings.Contains(message, "certificate"),
		strings.Contains(message, "unauthorized"), strings.Contains(message, "forbidden"):
		return Classification{Result: Degraded, Reason: "credential or certificate failure"}
	default:
		return Classification{Result: Degraded, Reason: "non-transport API error"}
	}
}

func classifyTransport(err error) Classification {
	if err == nil {
		return Classification{Result: Degraded, Reason: "transport wrapper without error"}
	}
	var dnsError *net.DNSError
	if errors.As(err, &dnsError) {
		return Classification{Result: Unavailable, Reason: "DNS resolution failure"}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return Classification{Result: Unavailable, Reason: "network deadline"}
	}
	return Classify(err)
}

// Status is the point-in-time API reachability state.
type Status struct {
	Classification
	APIUnavailableFor time.Duration
	StorageUnhealthy  bool
	CombinedOutage    bool
	CombinedOutageFor time.Duration
	LastChecked       time.Time
}

// Checker tracks API and storage clocks independently. Combined-outage grace
// starts only while both are bad and resets as soon as either recovers.
type Checker struct {
	probe   func(context.Context) error
	timeout time.Duration
	grace   time.Duration
	now     func() time.Time

	mu               sync.Mutex
	unavailableSince time.Time
	combinedSince    time.Time
	last             Status
}

func New(probe func(context.Context) error, timeout, grace time.Duration) *Checker {
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	if grace < 0 {
		grace = 0
	}
	return &Checker{probe: probe, timeout: timeout, grace: grace, now: time.Now}
}

// Now injects a clock for tests.
func (c *Checker) Now(now func() time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = now
}

// Check performs one live request and updates the independent clocks.
func (c *Checker) Check(ctx context.Context, storageUnhealthy bool) Status {
	c.mu.Lock()
	defer c.mu.Unlock()
	probeCtx, cancel := context.WithTimeout(ctx, c.timeout)
	err := c.probe(probeCtx)
	cancel()
	classification := Classify(err)
	now := c.now()
	switch classification.Result {
	case Unavailable:
		if c.unavailableSince.IsZero() {
			c.unavailableSince = now
		}
	default:
		c.unavailableSince = time.Time{}
	}
	if storageUnhealthy && classification.Result == Unavailable {
		if c.combinedSince.IsZero() {
			c.combinedSince = now
		}
	} else {
		c.combinedSince = time.Time{}
	}
	c.last = Status{
		Classification:   classification,
		StorageUnhealthy: storageUnhealthy,
		LastChecked:      now,
	}
	if !c.unavailableSince.IsZero() {
		c.last.APIUnavailableFor = now.Sub(c.unavailableSince)
	}
	if !c.combinedSince.IsZero() {
		c.last.CombinedOutageFor = now.Sub(c.combinedSince)
		c.last.CombinedOutage = c.last.CombinedOutageFor >= c.grace
	}
	return c.last
}

func (c *Checker) Snapshot() Status {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.last
}

// Run checks on every interval and calls onChange whenever the result or the
// combined-outage state changes. Storage health is supplied by the caller.
func (c *Checker) Run(
	ctx context.Context,
	interval time.Duration,
	storageUnhealthy func() bool,
	onChange func(Status),
) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	var previous Status
	for {
		status := c.Check(ctx, storageUnhealthy())
		if onChange != nil && (status.Result != previous.Result ||
			status.CombinedOutage != previous.CombinedOutage ||
			status.Reason != previous.Reason) {
			onChange(status)
		}
		previous = status
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
