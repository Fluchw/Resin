package platform

import (
	"net/netip"
	"regexp"
	"strings"
	"sync"

	"github.com/Resinat/Resin/internal/netutil"
	"github.com/Resinat/Resin/internal/node"
)

// DefaultPlatformID is the well-known UUID of the built-in Default platform.
const DefaultPlatformID = "00000000-0000-0000-0000-000000000000"

// DefaultPlatformName is the built-in platform name.
const DefaultPlatformName = "Default"

// GeoLookupFunc resolves an IP address to a lowercase ISO country code.
type GeoLookupFunc func(netip.Addr) string

// PoolRangeFunc iterates all nodes in the global pool.
type PoolRangeFunc func(fn func(node.Hash, *node.NodeEntry) bool)

// GetEntryFunc retrieves a node entry from the global pool by hash.
type GetEntryFunc func(node.Hash) (*node.NodeEntry, bool)

// ProbeConfig is the per-Platform secondary probe configuration.
//
// When Enabled is false the Platform behaves exactly as it did before the
// feature existed (the 7th routability condition is skipped entirely).
type ProbeConfig struct {
	Enabled    bool
	URL        string // probe target, e.g. https://gemini.google.com/app
	Method     string // GET (default) / POST
	Body       string // request body for POST
	IntervalNs int64  // 0 = follow the global probe interval
	// MaxFailures is the number of consecutive failed probes after which a node
	// is removed from this Platform's routable view. <= 0 means
	// DefaultProbeMaxFailures.
	MaxFailures int
	// CodeAllow is an optional status-code allow list. When non-empty it wins
	// over the default "2xx only" rule.
	CodeAllow []int
	// CodeDeny is an optional status-code deny list; deny always wins.
	CodeDeny []int
}

// Platform represents a routing platform with its filtered routable view.
type Platform struct {
	ID   string
	Name string

	// Filter configuration.
	RegexFilters  node.TagFilter
	RegionFilters []string // lowercase ISO codes, supports negation "!xx"

	// Other config fields.
	StickyTTLNs                      int64
	ReverseProxyMissAction           string
	ReverseProxyEmptyAccountBehavior string
	ReverseProxyFixedAccountHeader   string
	ReverseProxyFixedAccountHeaders  []string
	AllocationPolicy                 AllocationPolicy
	PassiveCircuitBreakerDisabled    bool

	// MaxLatencyMs drops nodes whose measured EWMA exceeds this threshold.
	// 0 disables the check. See evaluateNode step 7 for why it exists.
	MaxLatencyMs int

	// MinThroughputKBps drops nodes whose measured downstream throughput is
	// below this floor. 0 disables the check. See evaluateNode step 8.
	MinThroughputKBps int

	// Platform-level secondary probe configuration.
	// ProbeEnabled is the master switch: when false nothing below is consulted
	// and the routable view behaves exactly as before.
	ProbeEnabled     bool
	ProbeURL         string
	ProbeMethod      string
	ProbeBody        string
	ProbeIntervalNs  int64
	ProbeMaxFailures int
	ProbeCodeAllow   []int
	ProbeCodeDeny    []int

	// Routable view & its lock.
	// viewMu serializes both FullRebuild and NotifyDirty.
	view   *RoutableView
	viewMu sync.Mutex

	// probeFailures holds consecutive Platform-probe failure counts.
	// It defaults to the process-wide store so the probe scheduler (which only
	// knows a platform ID) and the view evaluation agree on the same numbers.
	// Tests may inject a private store.
	probeFailures *platformProbeFailure
}

// NewPlatform creates a Platform with an empty routable view.
// The regex slice is treated as MUST rules for compatibility with internal callers.
func NewPlatform(id, name string, regexFilters []*regexp.Regexp, regionFilters []string) *Platform {
	return NewPlatformWithTagFilter(id, name, node.TagFilter{Must: regexFilters}, regionFilters)
}

// NewPlatformWithTagFilter creates a Platform with compiled line-oriented tag rules.
func NewPlatformWithTagFilter(id, name string, regexFilters node.TagFilter, regionFilters []string) *Platform {
	return &Platform{
		ID:            id,
		Name:          name,
		RegexFilters:  regexFilters,
		RegionFilters: regionFilters,
		view:          NewRoutableView(),
		probeFailures: defaultProbeFailures,
	}
}

// SetProbeConfig applies the Platform-level secondary probe configuration.
//
// It keeps the original constructor signatures intact so existing callers and
// tests are untouched; callers that persist probe settings call this right
// after construction, before the Platform is registered or rebuilt.
//
// Setting the configuration also clears any recorded failure streaks for this
// Platform: a stale streak belongs to the previous configuration and must not
// keep nodes evicted under the new one.
func (p *Platform) SetProbeConfig(cfg ProbeConfig) {
	p.ProbeEnabled = cfg.Enabled
	p.ProbeURL = strings.TrimSpace(cfg.URL)
	p.ProbeMethod = strings.ToUpper(strings.TrimSpace(cfg.Method))
	if p.ProbeMethod == "" {
		p.ProbeMethod = "GET"
	}
	p.ProbeBody = cfg.Body
	p.ProbeIntervalNs = cfg.IntervalNs
	p.ProbeMaxFailures = cfg.MaxFailures
	if p.ProbeMaxFailures <= 0 {
		p.ProbeMaxFailures = DefaultProbeMaxFailures
	}
	p.ProbeCodeAllow = append([]int(nil), cfg.CodeAllow...)
	p.ProbeCodeDeny = append([]int(nil), cfg.CodeDeny...)

	// Probe configuration is not part of evaluateNode's viewMu-protected inputs,
	// but the failure store is shared process-wide and must be cleared so the
	// new configuration starts from a clean slate.
	p.ResetProbeFailures()
}

// ResetProbeFailures clears every recorded Platform-probe failure for this
// Platform. Call it whenever the probe configuration changes.
func (p *Platform) ResetProbeFailures() {
	if p == nil {
		return
	}
	store := p.probeFailures
	if store == nil {
		store = defaultProbeFailures
	}
	store.ClearPlatform(p.ID)
}

// ProbeFailures returns the consecutive-failure count for node h under this
// Platform. It is mainly useful for diagnostics and tests.
func (p *Platform) ProbeFailures(h node.Hash) int {
	if p == nil {
		return 0
	}
	store := p.probeFailures
	if store == nil {
		store = defaultProbeFailures
	}
	return store.Get(p.ID, h)
}

// View returns the platform's routable view as a read-only interface.
// External callers cannot Add/Remove/Clear — only FullRebuild and NotifyDirty can mutate.
func (p *Platform) View() ReadOnlyView {
	return p.view
}

// FullRebuild clears the routable view and re-evaluates all nodes from the pool.
// Acquires viewMu — any concurrent NotifyDirty calls block until rebuild completes.
func (p *Platform) FullRebuild(
	poolRange PoolRangeFunc,
	subLookup node.SubLookupFunc,
	geoLookup GeoLookupFunc,
) {
	p.viewMu.Lock()
	defer p.viewMu.Unlock()

	p.view.Clear()
	poolRange(func(h node.Hash, entry *node.NodeEntry) bool {
		if p.evaluateNode(entry, subLookup, geoLookup) {
			p.view.Add(h)
		}
		return true
	})
}

// NotifyDirty re-evaluates a single node and adds/removes it from the view.
// Acquires viewMu — serialized with FullRebuild.
func (p *Platform) NotifyDirty(
	h node.Hash,
	getEntry GetEntryFunc,
	subLookup node.SubLookupFunc,
	geoLookup GeoLookupFunc,
) {
	p.viewMu.Lock()
	defer p.viewMu.Unlock()

	entry, ok := getEntry(h)
	if !ok {
		// Node was deleted from pool.
		p.view.Remove(h)
		return
	}

	if p.evaluateNode(entry, subLookup, geoLookup) {
		p.view.Add(h)
	} else {
		p.view.Remove(h)
	}
}

// evaluateNode checks all filter conditions for platform routability.
func (p *Platform) evaluateNode(
	entry *node.NodeEntry,
	subLookup node.SubLookupFunc,
	geoLookup GeoLookupFunc,
) bool {
	// 0. Disabled nodes are never routable.
	if entry.IsDisabledBySubscriptions(subLookup) {
		return false
	}

	// 1. Healthy for routing (outbound ready + circuit not open).
	if !entry.IsHealthy() {
		return false
	}

	// 2. Tag regex match.
	if !entry.MatchTagFilter(p.RegexFilters, subLookup) {
		return false
	}

	// 3. Egress IP must be known.
	egressIP := entry.GetEgressIP()
	if !egressIP.IsValid() {
		return false
	}

	// 4. Region filter (when configured).
	if len(p.RegionFilters) > 0 {
		region := entry.GetRegion(geoLookup)
		if !MatchRegionFilter(region, p.RegionFilters) {
			return false
		}
	}

	// 5. Has at least one latency record.
	if !entry.HasLatency() {
		return false
	}

	// 6. Platform-level secondary probe (only when explicitly enabled).
	// Disabled platforms skip this entirely, keeping pre-feature behavior.
	if p.ProbeEnabled {
		if !p.probePassed(entry) {
			return false
		}
	}

	// 7. Latency threshold (only when configured). 0 keeps pre-feature behavior.
	// Step 5 only proves that a latency record exists; public-subscription nodes
	// are heavily long-tailed (median ~178ms, p90 ~1.5s, max ~11s), and the
	// slow tail is what makes large relay responses time out. Tag and region
	// filters cannot separate fast from slow nodes within one region, so drop
	// anything above the absolute threshold here.
	//
	// Measured against the Platform probe domain when the secondary probe is
	// on, because that is the only row describing *this* upstream's speed;
	// otherwise fall back to the authority/regular latency the platform sees.
	if p.MaxLatencyMs > 0 {
		if !p.latencyWithin(entry) {
			return false
		}
	}

	// 8. Throughput floor (only when configured). 0 keeps pre-feature behavior.
	// A node with no bandwidth sample is kept: unlike the latency threshold,
	// absence of a sample is normal here (low-traffic nodes never carry a body
	// large enough to measure), and being strict would empty the view after a
	// restart wipes the in-memory EWMA.
	if p.MinThroughputKBps > 0 {
		if !p.throughputAboveFloor(entry) {
			return false
		}
	}

	return true
}

// throughputAboveFloor reports whether entry's measured downstream throughput
// is at or above MinThroughputKBps. Nodes without a sample pass (see step 8).
func (p *Platform) throughputAboveFloor(entry *node.NodeEntry) bool {
	if p == nil || entry == nil || p.MinThroughputKBps <= 0 {
		return true
	}
	kbps := entry.GetThroughputKBps()
	if kbps <= 0 {
		return true // no evidence either way; do not evict
	}
	return kbps >= float64(p.MinThroughputKBps)
}

// latencyWithin reports whether entry's measured latency for this Platform's
// probe target is at or below MaxLatencyMs. A node with no usable measurement
// is treated as not routable: without data there is no evidence it is fast, and
// the whole point of the threshold is to keep the slow tail out.
func (p *Platform) latencyWithin(entry *node.NodeEntry) bool {
	if p == nil || entry == nil || p.MaxLatencyMs <= 0 {
		return true
	}
	if entry.LatencyTable == nil {
		return false
	}
	domain := PlatformProbeDomain(p.ProbeURL)
	if domain == "" {
		return true // no probe URL configured: cannot evaluate, do not over-filter
	}
	stats, ok := entry.LatencyTable.GetDomainStats(domain)
	if !ok {
		return false
	}
	ms := stats.Ewma.Milliseconds()
	if ms <= 0 {
		return false
	}
	return ms <= int64(p.MaxLatencyMs)
}

// ProbeDomain returns the latency-table domain key that Platform-level probe
// results are stored under: the eTLD+1 of ProbeURL.
//
// It is exported so the probe scheduler writes with exactly the same key that
// probePassed reads; any divergence would make passing nodes look unprobed.
//
// Note (see PLATFORM_PROBE_DESIGN.md §6.3 item 1): eTLD+1 collapses hostnames,
// so https://gemini.google.com/app and https://aistudio.google.com/ share the
// key "google.com". Probe-domain latency therefore can be shared with real
// traffic for the same registrable domain, which is an accepted trade-off.
func (p *Platform) ProbeDomain() string {
	if p == nil {
		return ""
	}
	return PlatformProbeDomain(p.ProbeURL)
}

// PlatformProbeDomain is the latency-table key for a Platform secondary probe.
//
// It is deliberately namespaced instead of using the bare eTLD+1. ExtractDomain
// folds https://gemini.google.com/app to "google.com", which:
//   - collides with real business traffic recorded under the same key, and
//   - lands in an authority bucket (LatencyAuthorities defaults to google.com),
//     polluting the P2C baseline with probe measurements.
//
// Namespacing keeps probe results in their own table slot, so the probe writer
// and the routable-view check agree while business statistics stay untouched.
func PlatformProbeDomain(probeURL string) string {
	d := netutil.ExtractDomain(probeURL)
	if d == "" {
		return ""
	}
	// The key must be IDEMPOTENT under netutil.ExtractDomain, because
	// ApplyFeedback() re-runs ExtractDomain on Feedback.Target before writing the
	// latency table. Measured behaviour (verified against the real PSL):
	//
	//	ExtractDomain("platform-probe:google.com") = "platform-probe"  // colon = host:port split
	//	ExtractDomain("probe.google.com")          = "google.com"      // dot  = eTLD+1 fold
	//	ExtractDomain("probe-google-com")          = "probe-google-com" // stable
	//
	// So the namespace is a leading label plus the domain with dots flattened to
	// dashes: probe-google-com. That survives the round-trip unchanged and cannot
	// collide with a real registrable domain.
	return platformProbeDomainPrefix + strings.ReplaceAll(d, ".", "-")
}

// platformProbeDomainPrefix namespaces Platform-probe latency keys. See
// PlatformProbeDomain for why the value must be ExtractDomain-idempotent.
const platformProbeDomainPrefix = "probe-"

// probePassed reports whether entry passed this Platform's secondary probe.
//
// Two independent signals must agree:
//
//  1. The consecutive-failure streak is below ProbeMaxFailures. Checking this
//     first is both cheaper than a latency lookup and slightly stronger: it
//     evicts a node as soon as the threshold is crossed, even while a stale
//     successful latency record from an earlier probe is still in the table.
//  2. The latency table holds a record for the probe URL's domain. A successful
//     Platform probe writes its measurement there (reusing the existing
//     node_latency persistence path), so the presence of that record is the
//     durable "passed" marker. Freshly added nodes have no record yet and are
//     therefore not routable here until the first successful probe.
func (p *Platform) probePassed(entry *node.NodeEntry) bool {
	if entry == nil {
		return false
	}

	maxFailures := p.ProbeMaxFailures
	if maxFailures <= 0 {
		maxFailures = DefaultProbeMaxFailures
	}
	store := p.probeFailures
	if store == nil {
		store = defaultProbeFailures
	}
	if store.Get(p.ID, entry.Hash) >= maxFailures {
		return false
	}

	if entry.LatencyTable == nil {
		return false
	}

	// Must use the same namespaced key the probe writer writes with (see
	// PlatformProbeDomain), otherwise a successful probe would never be visible.
	domain := PlatformProbeDomain(p.ProbeURL)
	if domain == "" {
		return false
	}
	_, ok := entry.LatencyTable.GetDomainStats(domain)
	return ok
}

// MatchRegionFilter applies include/exclude region filters.
// Positive entries (xx) build an include set; negative entries (!xx) build an exclude set.
// Unknown regions never match when region filters are configured.
// Final result is: region known AND (include empty OR region in include) AND (region not in exclude).
func MatchRegionFilter(region string, filters []string) bool {
	if len(filters) == 0 {
		return true
	}
	if region == "" {
		return false
	}

	included := false
	hasInclude := false

	for _, filter := range filters {
		if len(filter) > 0 && filter[0] == '!' {
			if region == filter[1:] {
				return false
			}
			continue
		}
		hasInclude = true
		if region == filter {
			included = true
		}
	}

	if hasInclude && !included {
		return false
	}
	return true
}
