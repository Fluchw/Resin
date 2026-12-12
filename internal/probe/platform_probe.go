package probe

import (
	"context"
	"fmt"
	"time"

	"github.com/Resinat/Resin/internal/node"
	"github.com/Resinat/Resin/internal/platform"
)

// PlatformFetcher executes one Platform-level secondary probe request through a
// node's outbound and returns the HTTP status code plus the observed latency.
//
// The plain Fetcher cannot serve this purpose: it is GET-only and drops the
// status code, while a secondary probe must judge a node by exactly that code
// (403/302 to the business target means unusable even though the TCP connection
// succeeded) and may need to hit a POST endpoint.
type PlatformFetcher func(ctx context.Context, hash node.Hash, method, url, body string) (statusCode int, latency time.Duration, err error)

// PlatformProbeSpec is the per-Platform secondary probe configuration as the
// ProbeManager needs it. The service layer resolves a Platform ID into this
// value, keeping the probe package free of model/platform dependencies.
type PlatformProbeSpec struct {
	ID     string
	URL    string
	Method string // "GET" (default) or "POST"
	Body   string // request body for POST

	// MaxFailures is how many consecutive failures evict the node.
	MaxFailures int
	// CodeAllow / CodeDeny implement the status-code rule. Deny always wins.
	// When both are empty, only 2xx counts as a pass.
	CodeAllow []int
	CodeDeny  []int
}

const (
	// defaultPlatformProbeTimeout bounds one secondary probe request.
	defaultPlatformProbeTimeout = 20 * time.Second
	// defaultLatencyDecayWindow matches the runtime config default.
	defaultLatencyDecayWindow = 10 * time.Minute
)

// probePassed reports whether an HTTP status code satisfies the rule.
//
// The default (both lists empty) accepts only 2xx. **3xx deliberately fails**:
// Google signals an IP ban by redirecting to google.com/sorry/index (302), a
// hard block rather than a normal redirect. Treating 3xx as a pass would keep
// banned nodes routable — the exact failure this feature exists to eliminate.
func probePassed(code int, allow, deny []int) bool {
	for _, c := range deny {
		if c == code {
			return false
		}
	}
	if len(allow) > 0 {
		for _, c := range allow {
			if c == code {
				return true
			}
		}
		return false
	}
	return code >= 200 && code < 300
}

// executePlatformProbe runs one Platform-level secondary probe for a node.
func (m *ProbeManager) executePlatformProbe(task probeTask) {
	if m.platformFetcher == nil {
		return
	}
	entry, ok := m.pool.GetEntry(task.key.hash)
	if !ok {
		return
	}
	if entry.IsDisabledBySubscriptions(m.pool.MakeSubLookup()) {
		return
	}
	if m.ensureOutbound != nil {
		m.ensureOutbound(task.key.hash)
	}
	if !entry.HasOutbound() {
		return
	}

	// Resolve settings for the owning Platform. A Platform that has since been
	// deleted or had probing disabled makes this task a no-op.
	spec, ok := m.platformSpec(task.key.platform)
	if !ok || spec.URL == "" {
		return
	}

	timeout := defaultPlatformProbeTimeout
	if m.platformProbeTimeout != nil {
		if d := m.platformProbeTimeout(); d > 0 {
			timeout = d
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	method := spec.Method
	if method == "" {
		method = "GET"
	}

	code, latency, err := m.platformFetcher(ctx, task.key.hash, method, spec.URL, spec.Body)

	passed := err == nil && probePassed(code, spec.CodeAllow, spec.CodeDeny)

	// The routable-view check reads the latency table keyed by the probe domain
	// (ExtractDomain folds to eTLD+1, e.g. https://gemini.google.com/app ->
	// "google.com"), so a pass MUST be recorded under that same key.
	domain := platformProbeDomain(spec.URL)
	version := entry.RoutingVersion()

	var msg string
	switch {
	case err != nil:
		msg = "platform probe: " + err.Error()
	case !passed:
		msg = fmt.Sprintf("platform probe: status %d rejected", code)
	}

	// IMPORTANT: a Platform probe must NOT carry node.Feedback.Result.
	//
	// applyFeedback() treats Result globally: Result=false increments the node's
	// FailureCount and eventually sets CircuitOpenSince, which evicts the node
	// from EVERY Platform's view; Result=true clears that global breaker. That
	// would let a target that is only blocked for one Platform (e.g. Gemini
	// returning 403) globally circuit-break a node that other Platforms still
	// serve fine, violating the "global pool owns circuit breaking" boundary.
	//
	// So: record reachability only (Target + Latency on success). The per-Platform
	// verdict lives in the failure counter that probePassed() consults, plus the
	// latency record that only the owning Platform's view reads.
	f := node.Feedback{Target: domain}
	if passed && latency > 0 {
		f.Latency = &latency
	}
	if !passed {
		f.LastError = &msg
	}
	m.pool.ApplyFeedback(task.key.hash, version, f)

	// Track the per-Platform consecutive-failure counter. This is the state that
	// actually gates this Platform's routable view; it never touches the global
	// circuit breaker.
	if passed {
		platform.ClearPlatformProbeFailure(task.key.platform, task.key.hash)
	} else if spec.MaxFailures > 0 {
		platform.IncrPlatformProbeFailure(task.key.platform, task.key.hash, spec.MaxFailures)
	}

	// Re-evaluate the node for the owning Platform so the routable view reflects
	// the fresh result immediately.
	if m.onPlatformNodeDirty != nil {
		m.onPlatformNodeDirty(task.key.platform, task.key.hash)
	}

	if m.onProbeEvent != nil {
		m.onProbeEvent("platform")
	}
}

// platformProbeDomain returns the latency-table key used for a Platform probe.
//
// The key is namespaced with a "platform-probe:" prefix so it can never collide
// with real business traffic statistics, and so it never lands in an authority
// bucket: LatencyAuthorities defaults to {gstatic.com, google.com, ...} and
// ExtractDomain folds https://gemini.google.com/app to plain "google.com", which
// would otherwise pollute the P2C baseline with probe measurements and get
// overwritten by the global latency probe (and vice versa).
//
// platform.Platform.ProbeDomain() applies the same namespacing, so the routable
// view and the probe writer always agree on the key.
func platformProbeDomain(probeURL string) string {
	return platform.PlatformProbeDomain(probeURL)
}

// platformSpec resolves a Platform ID into its probe settings.
func (m *ProbeManager) platformSpec(platformID string) (PlatformProbeSpec, bool) {
	if m.lookupPlatformProbe == nil {
		return PlatformProbeSpec{}, false
	}
	return m.lookupPlatformProbe(platformID)
}

// scanAndEnqueuePlatformProbes runs the Platform probe scan right after a global
// latency scan round, so secondary probes only ever see nodes the global probe
// has just accepted.
func (m *ProbeManager) scanAndEnqueuePlatformProbes() {
	if m.scanPlatformProbes != nil {
		m.scanPlatformProbes()
	}
}

// enqueuePlatformProbe queues a Platform secondary probe for one node.
func (m *ProbeManager) enqueuePlatformProbe(hash node.Hash, platformID string) bool {
	return m.enqueueProbeKey(probeTaskKey{
		hash:     hash,
		kind:     probeTaskKindPlatform,
		platform: platformID,
	}, probePriorityNormal)
}

// SetScanPlatformProbes installs the callback that schedules Platform-level
// secondary probes at the end of every global latency scan. It lets the service
// layer (which owns the Platform registry) drive the scan without the probe
// package depending on the service layer.
func (m *ProbeManager) SetScanPlatformProbes(fn func()) {
	m.scanPlatformProbes = fn
}

// EnqueuePlatformProbe submits one Platform-level secondary probe for a node.
// Enqueueing is idempotent: an already-queued or running task is coalesced.
func (m *ProbeManager) EnqueuePlatformProbe(h node.Hash, platformID string) {
	m.enqueuePlatformProbe(h, platformID)
}

// SetPlatformProbeResolver installs the Platform-spec resolver. The service
// layer owns the Platform registry, so it supplies this after construction.
func (m *ProbeManager) SetPlatformProbeResolver(fn func(platformID string) (PlatformProbeSpec, bool)) {
	m.lookupPlatformProbe = fn
}

// SetPlatformNodeDirtyHook installs the callback invoked after each Platform
// probe so the owning Platform re-evaluates the node.
func (m *ProbeManager) SetPlatformNodeDirtyHook(fn func(platformID string, hash node.Hash)) {
	m.onPlatformNodeDirty = fn
}

// SetPlatformProbeHooks installs all three service-owned hooks in one call:
// the scan scheduler, the Platform-spec resolver, and the post-probe dirty
// notifier. The service layer owns the Platform registry, so it supplies these
// after construction (the probe manager is built first).
func (m *ProbeManager) SetPlatformProbeHooks(
	scan func(),
	lookup func(platformID string) (PlatformProbeSpec, bool),
	dirty func(platformID string, h node.Hash),
) {
	m.scanPlatformProbes = scan
	m.lookupPlatformProbe = lookup
	m.onPlatformNodeDirty = dirty
}
