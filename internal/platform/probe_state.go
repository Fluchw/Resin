package platform

import (
	"sync"

	"github.com/Resinat/Resin/internal/node"
)

// DefaultProbeMaxFailures is the fallback consecutive-failure threshold used
// when a Platform configures ProbeMaxFailures <= 0.
//
// Rationale: a single failed probe is usually a transient network hiccup, so
// evicting on the first miss would make the routable view flap. Three
// consecutive failures give the probe scheduler two more chances to recover
// before the node is removed from the Platform's routable view.
const DefaultProbeMaxFailures = 3

// platformProbeFailure records consecutive Platform-level probe failures per
// (platform, node) pair.
//
// It is deliberately memory-only and never persisted:
//   - node_latency only stores successful measurements, so it cannot represent
//     a failure streak;
//   - after a restart the worst case is that a node needs DefaultProbeMaxFailures
//     more failed probes before it is evicted again, which is acceptable;
//   - avoiding a new table keeps the schema (and the migrations that other
//     parts of the system depend on) untouched.
//
// Counts saturate at the configured maximum, which bounds both memory growth
// and integer range: once a node is over the threshold, extra failures carry no
// additional information. The counter is cleared on the next successful probe.
type platformProbeFailure struct {
	mu sync.Mutex
	m  map[string]int // key: platformID + "|" + nodeHash hex
}

// newplatformProbeFailure creates an empty failure counter store.
func newPlatformProbeFailure() *platformProbeFailure {
	return &platformProbeFailure{m: make(map[string]int)}
}

// probeFailureKey builds the composite map key for a (platform, node) pair.
// The platform ID is a UUID and the node hash is fixed-length hex, so "|" is an
// unambiguous separator.
func probeFailureKey(platformID string, h node.Hash) string {
	return platformID + "|" + h.Hex()
}

// Incr increments the consecutive-failure count for (platformID, h) and
// returns the new value. The result saturates at max (defaulting to
// DefaultProbeMaxFailures when max <= 0) so the store cannot grow unbounded
// values for a permanently broken node.
func (s *platformProbeFailure) Incr(platformID string, h node.Hash, max int) int {
	if s == nil {
		return 0
	}
	if max <= 0 {
		max = DefaultProbeMaxFailures
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.m == nil {
		s.m = make(map[string]int)
	}
	key := probeFailureKey(platformID, h)
	next := s.m[key] + 1
	if next > max {
		next = max
	}
	s.m[key] = next
	return next
}

// Get returns the current consecutive-failure count for (platformID, h).
func (s *platformProbeFailure) Get(platformID string, h node.Hash) int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.m[probeFailureKey(platformID, h)]
}

// Clear resets the consecutive-failure count for (platformID, h).
// It is called on every successful Platform probe.
func (s *platformProbeFailure) Clear(platformID string, h node.Hash) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m, probeFailureKey(platformID, h))
}

// ClearPlatform resets every failure count belonging to platformID.
// It is called when the Platform's probe configuration changes, so a stale
// failure streak from the previous config cannot keep nodes evicted.
func (s *platformProbeFailure) ClearPlatform(platformID string) {
	if s == nil {
		return
	}
	prefix := platformID + "|"

	s.mu.Lock()
	defer s.mu.Unlock()
	for key := range s.m {
		if len(key) >= len(prefix) && key[:len(prefix)] == prefix {
			delete(s.m, key)
		}
	}
}

// Size reports the number of tracked (platform, node) failure streaks.
// Intended for tests and diagnostics.
func (s *platformProbeFailure) Size() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.m)
}

// defaultProbeFailures is the process-wide failure counter store shared by all
// Platforms. The probe scheduler (internal/probe) does not hold a *Platform, so
// it needs package-level entry points rather than a Platform method.
var defaultProbeFailures = newPlatformProbeFailure()

// IncrPlatformProbeFailure records a failed Platform-level probe for (platformID, h)
// and returns the new consecutive-failure count.
// This is the entry point used by the probe scheduler.
func IncrPlatformProbeFailure(platformID string, h node.Hash, max int) int {
	return defaultProbeFailures.Incr(platformID, h, max)
}

// GetPlatformProbeFailure returns the consecutive-failure count for (platformID, h).
func GetPlatformProbeFailure(platformID string, h node.Hash) int {
	return defaultProbeFailures.Get(platformID, h)
}

// ClearPlatformProbeFailure resets the counted failures for (platformID, h).
// Called after a successful Platform-level probe.
func ClearPlatformProbeFailure(platformID string, h node.Hash) {
	defaultProbeFailures.Clear(platformID, h)
}

// ClearPlatformProbeFailures resets all counted failures for platformID.
// Called when the Platform's probe configuration changes.
func ClearPlatformProbeFailures(platformID string) {
	defaultProbeFailures.ClearPlatform(platformID)
}
