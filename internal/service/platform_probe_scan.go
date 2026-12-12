package service

import (
	"log"
	"net/netip"
	"sync/atomic"
	"time"

	"github.com/Resinat/Resin/internal/node"
	"github.com/Resinat/Resin/internal/platform"
)

// ------------------------------------------------------------------
// Platform-level secondary probe: scheduling glue.
//
// The scan itself must live in the service layer, not in internal/probe: the
// probe manager only knows node hashes and task kinds, while deciding *which*
// nodes belong to a Platform requires the Platform's filters, the node pool and
// the subscriptions lookup — all of which the service layer already owns.
// ProbeManager therefore exposes a callback slot that the service fills in via
// WirePlatformProbeScan (see platform_probe_wiring.go).
//
// Design note — candidates come from the *pre-probe* filter set:
// evaluateNode drops a node as soon as its failure streak crosses
// ProbeMaxFailures. If the scheduler only walked the Platform's routable view,
// an evicted node would never be probed again and could never recover. So the
// scan re-evaluates conditions 0-5 (everything except the probe condition) and
// probes every node that would be routable if its probe passed.
// ------------------------------------------------------------------

// platformProbeScanner holds the probe-scan state owned by the service.
type platformProbeScanner struct {
	// probing is raised while a scan is in flight so overlapping timer ticks
	// cannot duplicate work. Scan is already cheap, but the enqueue itself fans
	// out over every node of every probing Platform.
	probing atomic.Bool

	// lastEnqueueNs maps "platformID|nodeHashHex" to the unix-nano timestamp of
	// the last enqueued Platform probe. It bounds the request rate per
	// (platform, node) independently of the global probe bookkeeping, since the
	// latency table is shared with the global probe and cannot tell which probe
	// wrote a record.
	lastEnqueue atomic.Pointer[map[string]int64]

	// scans and enqueued are counters exposed for tests and diagnostics.
	scans    atomic.Uint64
	enqueued atomic.Uint64
}

func newPlatformProbeScanner() *platformProbeScanner {
	s := &platformProbeScanner{}
	s.lastEnqueue.Store(&map[string]int64{})
	return s
}

// platformProbeScanner lazily builds the per-service scanner state.
func (s *ControlPlaneService) platformProbeState() *platformProbeScanner {
	s.probeScanOnce.Do(func() {
		s.probeScan = newPlatformProbeScanner()
	})
	return s.probeScan
}

// scanPlatformProbes walks every Platform with probing enabled and enqueues a
// Platform probe for each candidate node whose per-(platform, node) interval has
// elapsed. It is safe to call concurrently and from any goroutine.
//
// It is wired into ProbeManager as the ScanPlatformProbes callback, so it runs
// right after the global latency-probe scan; Platforms with probing disabled
// cost one boolean check each.
func (s *ControlPlaneService) scanPlatformProbes() {
	if s == nil || s.Pool == nil || s.platformProbeEnqueue == nil {
		return
	}

	state := s.platformProbeState()
	if !state.probing.CompareAndSwap(false, true) {
		return // a scan is already running; the next tick will catch up
	}
	defer state.probing.Store(false)

	state.scans.Add(1)

	now := time.Now()
	globalInterval := s.platformProbeGlobalInterval()
	subLookup := s.Pool.MakeSubLookup()
	var geoLookup func(netip.Addr) string
	if s.GeoIP != nil {
		geoLookup = s.GeoIP.Lookup
	}

	// Snapshot the previous enqueue timestamps and build the next map as we go,
	// so stale entries for removed platforms/nodes age out instead of growing
	// without bound.
	previous := *state.lastEnqueue.Load()
	next := make(map[string]int64, len(previous))
	defer state.lastEnqueue.Store(&next)

	s.Pool.RangePlatforms(func(p *platform.Platform) bool {
		if p == nil || !p.ProbeEnabled {
			return true
		}
		interval := globalInterval
		if p.ProbeIntervalNs > 0 {
			interval = time.Duration(p.ProbeIntervalNs)
		}
		if interval <= 0 {
			return true // no usable interval yet (runtime config not loaded)
		}
		lookahead := platformProbeLookahead(interval)

		s.Pool.Range(func(h node.Hash, entry *node.NodeEntry) bool {
			if entry == nil {
				return true
			}
			// The node must still satisfy the Platform's static filters; only the
			// probe condition itself is excluded so evicted nodes stay probeable.
			if !platformProbeCandidate(p, entry, subLookup, geoLookup) {
				return true
			}
			key := platformProbeKey(p.ID, h)
			if last, ok := previous[key]; ok {
				if now.UnixNano() < last+interval.Nanoseconds()-lookahead.Nanoseconds() {
					next[key] = last
					return true
				}
			}
			next[key] = now.UnixNano()
			if s.platformProbeEnqueue != nil && s.platformProbeEnqueue(h, p.ID) {
				state.enqueued.Add(1)
			}
			return true
		})
		return true
	})
}

// platformProbeGlobalInterval returns the fallback probe interval used when a
// Platform does not configure its own (ProbeIntervalNs == 0). It follows the
// global latency-probe interval so "0 = follow global" stays literally true.
func (s *ControlPlaneService) platformProbeGlobalInterval() time.Duration {
	if s != nil && s.RuntimeCfg != nil {
		if cfg := s.RuntimeCfg.Load(); cfg != nil {
			if d := cfg.MaxLatencyTestInterval.Std(); d > 0 {
				return d
			}
		}
	}
	return time.Hour // matches config.NewDefaultRuntimeConfig
}

// platformProbeLookahead mirrors the global probe scanners: a task enqueued a
// few seconds early is better than one that misses its tick.
func platformProbeLookahead(interval time.Duration) time.Duration {
	const maxLookahead = 15 * time.Second
	if interval < 2*time.Minute {
		return interval / 8
	}
	return maxLookahead
}

// platformProbeKey builds the (platform, node) bookkeeping key.
func platformProbeKey(platformID string, h node.Hash) string {
	return platformID + "|" + h.Hex()
}

// platformProbeCandidate reports whether entry satisfies every Platform filter
// except the Platform-level probe condition itself.
//
// This intentionally mirrors the pre-probe part of platform.evaluateNode:
// internal/platform does not export a "static filters only" predicate, and
// adding one there is outside this task's write scope. Keeping the mirror
// adjacent to the probe scheduler makes a future change to evaluateNode's
// filter order easy to spot.
func platformProbeCandidate(
	p *platform.Platform,
	entry *node.NodeEntry,
	subLookup node.SubLookupFunc,
	geoLookup func(netip.Addr) string,
) bool {
	if entry.IsDisabledBySubscriptions(subLookup) {
		return false
	}
	if !entry.IsHealthy() {
		return false
	}
	if !entry.MatchTagFilter(p.RegexFilters, subLookup) {
		return false
	}
	if !entry.GetEgressIP().IsValid() {
		return false
	}
	if len(p.RegionFilters) > 0 {
		region := entry.GetRegion(geoLookup)
		if !platform.MatchRegionFilter(region, p.RegionFilters) {
			return false
		}
	}
	// Nodes with no latency record at all are still probed: the Platform probe is
	// exactly what creates the domain record that makes them routable here.
	return true
}

// geoLookupFunc returns the pool's geo lookup for platform re-evaluation, or nil
// when no GeoIP service is configured (platform.evaluateNode treats nil as
// "region unknown", which is the same behavior as a service without GeoIP).
func (s *ControlPlaneService) geoLookupFunc() platform.GeoLookupFunc {
	if s == nil || s.GeoIP == nil {
		return nil
	}
	return s.GeoIP.Lookup
}

// ProbePlatformNow runs one immediate Platform-level secondary probe round for
// every node currently eligible for that Platform (the same candidate set the
// periodic scan uses), bypassing the per-node interval check.
//
// It is the manual counterpart of the scheduled scan: the caller wants a fresh
// verdict now rather than waiting for the next tick. Probing is asynchronous
// (tasks go through the shared probe queue/worker pool), so the return value
// reports how many tasks were enqueued, not how many passed.
func (s *ControlPlaneService) ProbePlatformNow(platformID string) (ProbeNowResult, error) {
	result := ProbeNowResult{}
	if s == nil || s.Pool == nil {
		return result, internal("probe: service not initialized", nil)
	}
	plat, ok := s.Pool.GetPlatform(platformID)
	if !ok || plat == nil {
		return result, notFound("platform not found")
	}
	if !plat.ProbeEnabled {
		return result, invalidArg("secondary probe is not enabled for this platform")
	}
	if plat.ProbeURL == "" {
		return result, invalidArg("probe_url is empty")
	}
	if s.platformProbeEnqueue == nil {
		return result, internal("probe: probe manager is not wired", nil)
	}

	subLookup := s.Pool.MakeSubLookup()
	var geoLookup func(netip.Addr) string
	if s.GeoIP != nil {
		geoLookup = s.GeoIP.Lookup
	}

	result.RoutableBefore = plat.View().Size()
	s.Pool.Range(func(h node.Hash, entry *node.NodeEntry) bool {
		if entry == nil {
			return true
		}
		if !platformProbeCandidate(plat, entry, subLookup, geoLookup) {
			return true
		}
		result.Candidates++
		if s.platformProbeEnqueue(h, plat.ID) {
			result.Enqueued++
		}
		return true
	})
	log.Printf("[platform-probe] %s: manual probe enqueued %d/%d candidates (routable before=%d)",
		plat.Name, result.Enqueued, result.Candidates, result.RoutableBefore)
	return result, nil
}

// ProbeNowResult reports what a manual Platform probe round did.
type ProbeNowResult struct {
	Candidates     int `json:"candidates"`
	Enqueued       int `json:"enqueued"`
	RoutableBefore int `json:"routable_before"`
}
