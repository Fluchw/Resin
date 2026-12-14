package node

import (
	"math"
	"net/netip"
	"sync/atomic"
	"time"
)

type RoutingRole uint8

const (
	RoleOrdinary RoutingRole = iota
	RoleChain
	RoleRelay
)

// Versions are process-unique, including when a deleted hash is re-added.
var nextRoutingVersion atomic.Uint64

func (e *NodeEntry) RoutingRole() RoutingRole {
	return RoutingRole(e.routingState.Load() & 3)
}

func (e *NodeEntry) RoutingVersion() uint64 { return e.routingState.Load() >> 2 }

// RestoreRoutingMode is only used before bootstrap workers start. Cached
// health is tagged with its mode so a changed subscription invalidates it.
func (e *NodeEntry) RestoreRoutingMode(chain bool) {
	role := RoleOrdinary
	if chain {
		role = RoleChain
	}
	e.routingState.Store(e.RoutingVersion()<<2 | uint64(role))
}

// UpdateRoutingRole requires the owning pool's per-node atomic update.
func (e *NodeEntry) UpdateRoutingRole(role RoutingRole) (bool, []string) {

	previous := e.routingState.Load()
	oldRole := RoutingRole(previous & 3)
	if oldRole == role {
		return false, nil
	}
	version := previous >> 2
	changed := (oldRole == RoleChain) != (role == RoleChain)
	var domains []string
	if changed {
		version = nextRoutingVersion.Add(1)
		e.SetLastError("")
		e.FailureCount.Store(0)
		e.CircuitOpenSince.Store(time.Now().UnixNano())
		e.CircuitGeneration.Add(1)
		e.egressIP.Store(nil)
		e.LastEgressUpdate.Store(0)
		e.LastLatencyProbeAttempt.Store(0)
		e.LastAuthorityLatencyProbeAttempt.Store(0)
		e.LastEgressUpdateAttempt.Store(0)
		if e.LatencyTable != nil {
			domains = e.LatencyTable.Clear()
		}
	}
	e.routingState.Store(version<<2 | uint64(role))
	return changed, domains
}

// Feedback is applied to one specific published mode. Nil samples record an
// attempt; Result=nil means that no health conclusion can be drawn.
type Feedback struct {
	Result     *bool
	Err        error // optional failure evidence; never persisted
	Relay      RelayInfo
	Target     string
	Latency    *time.Duration
	Egress     bool
	IP         *netip.Addr
	Region     *string
	LastError  *string
	PlatformID string

	// ThroughputKBps is the measured downstream throughput for a successful
	// request: ingress bytes divided by the transfer time (excluding first-byte
	// wait). Zero means "no usable measurement".
	//
	// Why it exists: resin's latency EWMA is measured against generate_204 (an
	// empty response), so it only reflects round-trip time. Public-subscription
	// nodes are frequently low-latency but extremely low-bandwidth — one node
	// measured 60.8ms latency and 2.4 KB/s throughput, taking 43 minutes to move
	// 6.3MB. Latency cannot rank those; throughput can.
	ThroughputKBps float64
}

// throughputEWMAAlpha weights the newest throughput sample. 0.3 keeps the
// estimate responsive to a node that degrades suddenly while still smoothing
// single-request noise (a small response can look fast by luck).
const throughputEWMAAlpha = 0.3

// UpdateThroughput folds one measured throughput sample (KB/s) into the node's
// EWMA. Non-positive samples are ignored: they carry no bandwidth information
// and would otherwise drag a healthy node toward zero.
func (e *NodeEntry) UpdateThroughput(kbps float64) {
	if e == nil || kbps <= 0 {
		return
	}
	oldBits := e.ThroughputEWMAKBps.Load()
	if oldBits == 0 {
		e.ThroughputEWMAKBps.Store(math.Float64bits(kbps))
		return
	}
	old := math.Float64frombits(oldBits)
	next := throughputEWMAAlpha*kbps + (1-throughputEWMAAlpha)*old
	e.ThroughputEWMAKBps.Store(math.Float64bits(next))
}

// GetThroughputKBps returns the EWMA downstream throughput in KB/s, or 0 when no
// sample has been recorded yet.
func (e *NodeEntry) GetThroughputKBps() float64 {
	if e == nil {
		return 0
	}
	bits := e.ThroughputEWMAKBps.Load()
	if bits == 0 {
		return 0
	}
	return math.Float64frombits(bits)
}
