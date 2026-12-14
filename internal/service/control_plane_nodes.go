package service

import (
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/Resinat/Resin/internal/node"
	"github.com/Resinat/Resin/internal/probe"
	"github.com/Resinat/Resin/internal/subscription"
)

// ------------------------------------------------------------------
// Nodes
// ------------------------------------------------------------------

// NodeFilters holds query filters for listing nodes.
type NodeFilters struct {
	PlatformID     *string
	SubscriptionID *string
	Enabled        *bool
	Region         *string
	CircuitOpen    *bool
	HasOutbound    *bool
	EgressIP       *string
	ProbedSince    *time.Time
	TagKeyword     *string
}

// ListNodes returns nodes from the pool with optional filters.
func (s *ControlPlaneService) ListNodes(filters NodeFilters) ([]NodeSummary, error) {
	var subLookup node.SubLookupFunc
	if s != nil && s.Pool != nil {
		subLookup = s.Pool.MakeSubLookup()
	}

	// If platform_id filter, get the platform view.
	var platformView map[node.Hash]struct{}
	if filters.PlatformID != nil {
		plat, ok := s.Pool.GetPlatform(*filters.PlatformID)
		if !ok {
			return nil, notFound("platform not found")
		}
		platformView = make(map[node.Hash]struct{}, plat.View().Size())
		plat.View().Range(func(h node.Hash) bool {
			platformView[h] = struct{}{}
			return true
		})
	}

	var subNodes map[node.Hash]struct{}
	if filters.SubscriptionID != nil {
		sub := s.SubMgr.Lookup(*filters.SubscriptionID)
		if sub == nil {
			return nil, notFound("subscription not found")
		}
		subNodes = make(map[node.Hash]struct{})
		sub.ManagedNodes().RangeNodes(func(h node.Hash, managed subscription.ManagedNode) bool {
			if managed.Evicted {
				return true
			}
			subNodes[h] = struct{}{}
			return true
		})
	}

	var result []NodeSummary
	appendIfMatched := func(h node.Hash, entry *node.NodeEntry) {
		if !s.nodeEntryMatchesFilters(entry, filters, subLookup) {
			return
		}
		result = append(result, s.nodeEntryToSummary(h, entry))
	}

	appendIfMatchedHash := func(h node.Hash) {
		entry, ok := s.Pool.GetEntry(h)
		if !ok {
			return
		}
		appendIfMatched(h, entry)
	}

	switch {
	case platformView != nil && subNodes != nil:
		// Iterate the smaller candidate set, then intersect by membership.
		if len(platformView) <= len(subNodes) {
			for h := range platformView {
				if _, ok := subNodes[h]; !ok {
					continue
				}
				appendIfMatchedHash(h)
			}
		} else {
			for h := range subNodes {
				if _, ok := platformView[h]; !ok {
					continue
				}
				appendIfMatchedHash(h)
			}
		}
	case platformView != nil:
		for h := range platformView {
			appendIfMatchedHash(h)
		}
	case subNodes != nil:
		for h := range subNodes {
			appendIfMatchedHash(h)
		}
	default:
		s.Pool.Range(func(h node.Hash, entry *node.NodeEntry) bool {
			appendIfMatched(h, entry)
			return true
		})
	}

	if result == nil {
		result = []NodeSummary{}
	}
	return result, nil
}

func (s *ControlPlaneService) nodeEntryMatchesFilters(
	entry *node.NodeEntry,
	filters NodeFilters,
	subLookup node.SubLookupFunc,
) bool {
	// Enabled/disabled filter.
	if filters.Enabled != nil {
		enabled := true
		if subLookup != nil {
			enabled = entry.HasEnabledSubscription(subLookup)
		}
		if enabled != *filters.Enabled {
			return false
		}
	}

	// Node tag fuzzy search filter.
	if filters.TagKeyword != nil {
		keyword := strings.ToLower(strings.TrimSpace(*filters.TagKeyword))
		if keyword != "" {
			matched := false
			for _, subID := range entry.SubscriptionIDs() {
				sub := s.SubMgr.Lookup(subID)
				if sub == nil {
					continue
				}
				managed, ok := sub.ManagedNodes().LoadNode(entry.Hash)
				if !ok {
					continue
				}
				tags := managed.Tags
				for _, tag := range tags {
					displayTag := sub.Name() + "/" + tag
					if strings.Contains(strings.ToLower(displayTag), keyword) {
						matched = true
						break
					}
				}
				if matched {
					break
				}
			}
			if !matched {
				return false
			}
		}
	}

	// Region filter.
	if filters.Region != nil {
		region := entry.GetRegion(nil)
		if s.GeoIP != nil {
			region = entry.GetRegion(s.GeoIP.Lookup)
		}
		if region == "" || region != *filters.Region {
			return false
		}
	}
	// Circuit open filter.
	if filters.CircuitOpen != nil {
		if entry.IsCircuitOpen() != *filters.CircuitOpen {
			return false
		}
	}
	// Has outbound filter.
	if filters.HasOutbound != nil {
		if entry.HasOutbound() != *filters.HasOutbound {
			return false
		}
	}
	// Egress IP filter.
	if filters.EgressIP != nil {
		egressIP := entry.GetEgressIP()
		if !egressIP.IsValid() || egressIP.String() != *filters.EgressIP {
			return false
		}
	}
	// Probed since filter.
	if filters.ProbedSince != nil {
		lastUpdate := entry.LastLatencyProbeAttempt.Load()
		if lastUpdate < filters.ProbedSince.UnixNano() {
			return false
		}
	}
	return true
}

// GetNode returns a single node by hash.
func (s *ControlPlaneService) GetNode(hashStr string) (*NodeSummary, error) {
	h, err := node.ParseHex(hashStr)
	if err != nil {
		return nil, invalidArg("node_hash: invalid format")
	}
	entry, ok := s.Pool.GetEntry(h)
	if !ok {
		return nil, notFound("node not found")
	}
	ns := s.nodeEntryToSummary(h, entry)
	return &ns, nil
}

// ProbeEgress triggers a synchronous egress probe and returns results.
func (s *ControlPlaneService) ProbeEgress(hashStr string) (*probe.EgressProbeResult, error) {
	h, err := node.ParseHex(hashStr)
	if err != nil {
		return nil, invalidArg("node_hash: invalid format")
	}
	entry, ok := s.Pool.GetEntry(h)
	if !ok {
		return nil, notFound("node not found")
	}
	result, err := s.ProbeMgr.ProbeEgressSync(h)
	if err != nil {
		return nil, internal("egress probe failed", err)
	}
	result.Region = entry.GetRegion(nil)
	if s.GeoIP != nil {
		result.Region = entry.GetRegion(s.GeoIP.Lookup)
	}
	return result, nil
}

// ProbeLatency triggers a synchronous latency probe and returns results.
func (s *ControlPlaneService) ProbeLatency(hashStr string) (*probe.LatencyProbeResult, error) {
	h, err := node.ParseHex(hashStr)
	if err != nil {
		return nil, invalidArg("node_hash: invalid format")
	}
	if _, ok := s.Pool.GetEntry(h); !ok {
		return nil, notFound("node not found")
	}
	result, err := s.ProbeMgr.ProbeLatencySync(h)
	if err != nil {
		return nil, internal("latency probe failed", err)
	}
	return result, nil
}

// ProbeThroughput runs a synchronous downstream-bandwidth probe for one node.
func (s *ControlPlaneService) ProbeThroughput(hashStr string) (*probe.ThroughputProbeResult, error) {
	h, err := node.ParseHex(hashStr)
	if err != nil {
		return nil, invalidArg("node_hash: invalid format")
	}
	if _, ok := s.Pool.GetEntry(h); !ok {
		return nil, notFound("node not found")
	}
	result, err := s.ProbeMgr.ProbeThroughputSync(h, "")
	if err != nil && result == nil {
		return nil, internal("throughput probe failed", err)
	}
	return result, nil
}

// ThroughputSweepResult summarizes a Platform-wide throughput sweep.
type ThroughputSweepResult struct {
	PlatformID string `json:"platform_id"`
	Tested     int    `json:"tested"`
	Succeeded  int    `json:"succeeded"`
	Failed     int    `json:"failed"`
	// Fast counts nodes at or above the Platform floor (0 when no floor is set).
	Fast int `json:"fast"`
	// Slow counts nodes below the floor.
	Slow int `json:"slow"`
	// FloorKBps echoes the Platform's configured min_throughput_kbps.
	FloorKBps int `json:"floor_kbps"`
}

// SweepPlatformThroughput probes downstream bandwidth for every node currently
// eligible for the Platform (the same pre-throughput candidate set), so the
// bandwidth floor can take effect without waiting for organic traffic.
//
// concurrency bounds simultaneous downloads; each worker owns one node at a
// time. The sweep is synchronous and returns when every node has been probed,
// because callers use the counts to decide whether to enable the floor.
func (s *ControlPlaneService) SweepPlatformThroughput(
	platformID string,
	concurrency int,
	limit int,
) (ThroughputSweepResult, error) {
	result := ThroughputSweepResult{PlatformID: platformID}
	if s == nil || s.Pool == nil || s.ProbeMgr == nil {
		return result, internal("probe: service not initialized", nil)
	}
	plat, ok := s.Pool.GetPlatform(platformID)
	if !ok || plat == nil {
		return result, notFound("platform not found")
	}
	result.FloorKBps = plat.MinThroughputKBps

	subLookup := s.Pool.MakeSubLookup()
	var geoLookup func(netip.Addr) string
	if s.GeoIP != nil {
		geoLookup = s.GeoIP.Lookup
	}

	// Collect candidates first: the pool must not be iterated while workers run,
	// and we want a stable list even if the routable view shifts mid-sweep.
	var hashes []node.Hash
	s.Pool.Range(func(h node.Hash, entry *node.NodeEntry) bool {
		if entry == nil {
			return true
		}
		if !platformProbeCandidate(plat, entry, subLookup, geoLookup) {
			return true
		}
		hashes = append(hashes, h)
		return true
	})
	if limit > 0 && len(hashes) > limit {
		hashes = hashes[:limit]
	}

	if concurrency <= 0 {
		concurrency = 16
	}
	if concurrency > 64 {
		concurrency = 64
	}

	var mu sync.Mutex
	sem := make(chan struct{}, concurrency)
	var wg sync.WaitGroup
	for _, h := range hashes {
		wg.Add(1)
		sem <- struct{}{}
		go func(h node.Hash) {
			defer wg.Done()
			defer func() { <-sem }()
			res, err := s.ProbeMgr.ProbeThroughputSync(h, "")

			mu.Lock()
			defer mu.Unlock()
			result.Tested++
			if err != nil || res == nil || res.Error != "" {
				result.Failed++
				return
			}
			result.Succeeded++
			if result.FloorKBps > 0 {
				// Judge on the fresh sample, not the EWMA: one slow probe on a node
				// with a stale fast estimate would otherwise be counted as fast.
				if res.KBps >= float64(result.FloorKBps) {
					result.Fast++
				} else {
					result.Slow++
				}
			}
		}(h)
	}
	wg.Wait()
	return result, nil
}
