// Package model defines domain structs shared across the persistence layer.
package model

import "encoding/json"

// Platform represents a routing platform.
type Platform struct {
	ID                               string `json:"id"`
	Name                             string `json:"name"`
	StickyTTLNs                      int64  `json:"sticky_ttl_ns"`
	RegexFilters                     []string
	RegionFilters                    []string
	ReverseProxyMissAction           string `json:"reverse_proxy_miss_action"`
	ReverseProxyEmptyAccountBehavior string `json:"reverse_proxy_empty_account_behavior"`
	ReverseProxyFixedAccountHeader   string `json:"reverse_proxy_fixed_account_header"`
	AllocationPolicy                 string `json:"allocation_policy"`
	PassiveCircuitBreakerDisabled    bool   `json:"passive_circuit_breaker_disabled"`

	// Probe* implement the per-Platform secondary probe: after the global probe
	// has filtered the node pool, each node is probed once more against the
	// Platform-specific URL and only nodes that pass may be routed here.
	// ProbeEnabled defaults to false, in which case behavior is identical to
	// before this feature existed (zero extra cost).
	ProbeEnabled     bool   `json:"probe_enabled"`
	ProbeURL         string `json:"probe_url"`          // e.g. https://gemini.google.com/app
	ProbeMethod      string `json:"probe_method"`       // GET (default) / POST
	ProbeBody        string `json:"probe_body"`         // request body for POST
	ProbeIntervalNs  int64  `json:"probe_interval_ns"`  // 0 = follow the global probe interval
	ProbeMaxFailures int    `json:"probe_max_failures"` // default 3
	ProbeCodeAllow   []int  `json:"probe_code_allow"`   // non-empty wins over the 2xx-only default
	ProbeCodeDeny    []int  `json:"probe_code_deny"`    // deny always wins over allow

	// MaxLatencyMs drops nodes whose EWMA latency exceeds this threshold.
	// 0 disables the check, keeping pre-existing behavior.
	// Motivation: evaluateNode step 5 only requires that a latency record
	// exists, which proves a probe once succeeded but says nothing about speed.
	// The observed distribution is heavily long-tailed (median ~178ms, p90
	// ~1.5s, max ~11s on public subscriptions), so a few very slow nodes can
	// dominate request latency. Tag/region filters cannot separate fast from
	// slow nodes inside the same region, so an absolute threshold is needed.
	MaxLatencyMs int `json:"max_latency_ms"`

	// MinThroughputKBps drops nodes whose measured downstream throughput is
	// below this floor. 0 disables the check.
	//
	// Latency and throughput are independent axes and public-subscription nodes
	// routinely excel at one while failing the other: one node measured 60.8ms
	// latency (better than many healthy peers) yet only 2.4 KB/s throughput,
	// needing 43 minutes for a 6.3MB response. Latency alone cannot rank those,
	// so the routable view needs the bandwidth floor as a separate condition.
	MinThroughputKBps int `json:"min_throughput_kbps"`

	UpdatedAtNs int64 `json:"updated_at_ns"`
}

// Subscription represents a node subscription source.
type Subscription struct {
	ID                        string `json:"id"`
	Name                      string `json:"name"`
	SourceType                string `json:"source_type"`
	URL                       string `json:"url"`
	Content                   string `json:"content"`
	UpdateIntervalNs          int64  `json:"update_interval_ns"`
	Enabled                   bool   `json:"enabled"`
	DefaultRoutingDisabled    bool   `json:"default_routing_disabled"`
	Ephemeral                 bool   `json:"ephemeral"`
	IncrementalAliveNodes     bool   `json:"incremental_alive_nodes"`
	ChainProxy                bool   `json:"chain_proxy"`
	ChainRelay                bool   `json:"chain_relay"`
	EphemeralNodeEvictDelayNs int64  `json:"ephemeral_node_evict_delay_ns"`
	CreatedAtNs               int64  `json:"created_at_ns"`
	UpdatedAtNs               int64  `json:"updated_at_ns"`
}

// Endpoint represents a persisted custom inbound listener. The environment-
// defined default endpoint is synthesized at runtime and is never stored here.
type Endpoint struct {
	ID                   string `json:"id"`
	Port                 int    `json:"port"`
	Enabled              bool   `json:"enabled"`
	AllowManagement      bool   `json:"allow_management"`
	AllowProxy           bool   `json:"allow_proxy"`
	RequireProxyAuthInfo bool   `json:"require_proxy_auth_info"`
	AllowHTTPForward     bool   `json:"allow_http_forward"`
	AllowHTTPReverse     bool   `json:"allow_http_reverse"`
	AllowSOCKS5          bool   `json:"allow_socks5"`
	CreatedAtNs          int64  `json:"created_at_ns"`
	UpdatedAtNs          int64  `json:"updated_at_ns"`
}

// AccountHeaderRule defines header extraction rules for reverse proxy account matching.
type AccountHeaderRule struct {
	URLPrefix   string `json:"url_prefix"`
	Headers     []string
	UpdatedAtNs int64 `json:"updated_at_ns"`
}

// NodeStatic holds the immutable portion of a node's data.
type NodeStatic struct {
	Hash        string          `json:"hash"`
	RawOptions  json.RawMessage `json:"raw_options_json"`
	CreatedAtNs int64           `json:"created_at_ns"`
}

// NodeDynamic holds the mutable runtime state of a node.
type NodeDynamic struct {
	ChainProxy                         bool   `json:"chain_proxy"`
	Hash                               string `json:"hash"`
	FailureCount                       int    `json:"failure_count"`
	CircuitOpenSince                   int64  `json:"circuit_open_since"`
	EgressIP                           string `json:"egress_ip"`
	EgressRegion                       string `json:"egress_region"`
	EgressUpdatedAtNs                  int64  `json:"egress_updated_at_ns"`
	LastLatencyProbeAttemptNs          int64  `json:"last_latency_probe_attempt_ns"`
	LastAuthorityLatencyProbeAttemptNs int64  `json:"last_authority_latency_probe_attempt_ns"`
	LastEgressUpdateAttemptNs          int64  `json:"last_egress_update_attempt_ns"`
	// ThroughputEWMAKBpsBits stores the float64 bits of the downstream
	// throughput EWMA (KB/s). Persisting it matters: without a stored value
	// every resin restart wipes the bandwidth estimate, and because nodes
	// without a sample are kept, the min_throughput_kbps floor silently stops
	// filtering until enough traffic is re-observed.
	ThroughputEWMAKBpsBits uint64 `json:"throughput_ewma_kbps_bits"`
}

// NodeLatency holds per-domain latency statistics for a node.
type NodeLatency struct {
	ChainProxy    bool   `json:"chain_proxy"`
	NodeHash      string `json:"node_hash"`
	Domain        string `json:"domain"`
	EwmaNs        int64  `json:"ewma_ns"`
	LastUpdatedNs int64  `json:"last_updated_ns"`
}

// NodeLatencyKey is the composite primary key for node_latency.
type NodeLatencyKey struct {
	NodeHash string
	Domain   string
}

// Lease represents a sticky routing lease.
type Lease struct {
	PlatformID     string `json:"platform_id"`
	Account        string `json:"account"`
	NodeHash       string `json:"node_hash"`
	EgressIP       string `json:"egress_ip"`
	CreatedAtNs    int64  `json:"created_at_ns"`
	ExpiryNs       int64  `json:"expiry_ns"`
	LastAccessedNs int64  `json:"last_accessed_ns"`
}

// LeaseKey is the composite primary key for leases.
type LeaseKey struct {
	PlatformID string
	Account    string
}

// SubscriptionNode links a subscription to a node with tags.
type SubscriptionNode struct {
	SubscriptionID string `json:"subscription_id"`
	NodeHash       string `json:"node_hash"`
	Tags           []string
	Evicted        bool `json:"evicted"`
}

// SubscriptionNodeKey is the composite primary key for subscription_nodes.
type SubscriptionNodeKey struct {
	SubscriptionID string
	NodeHash       string
}
