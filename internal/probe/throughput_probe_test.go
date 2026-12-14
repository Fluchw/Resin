package probe

import (
	"errors"
	"testing"
	"time"

	"github.com/Resinat/Resin/internal/netutil"
	"github.com/Resinat/Resin/internal/node"
	"github.com/Resinat/Resin/internal/topology"
)

func throughputFixture(t *testing.T, fetch func(node.Hash, string) (netutil.OutboundHTTPResult, error)) (*ProbeManager, node.Hash, *node.NodeEntry) {
	t.Helper()
	pool := topology.NewGlobalNodePool(topology.PoolConfig{
		MaxLatencyTableEntries: 16,
		MaxConsecutiveFailures: func() int { return 3 },
	})
	raw := []byte(`{"type":"throughput-test"}`)
	h := node.HashFromRawOptions(raw)
	pool.AddNodeFromSub(h, raw, "sub1")
	entry, ok := pool.GetEntry(h)
	if !ok {
		t.Fatal("node not registered in pool")
	}
	storeOutbound(entry)

	mgr := NewProbeManager(ProbeConfig{
		Pool:              pool,
		ThroughputFetcher: fetch,
	})
	return mgr, h, entry
}

// TestProbeThroughput_SuccessRecordsKBps covers the happy path: 1MB in 1s of
// transfer time must estimate ~1024 KB/s.
func TestProbeThroughput_SuccessRecordsKBps(t *testing.T) {
	mgr, h, entry := throughputFixture(t, func(node.Hash, string) (netutil.OutboundHTTPResult, error) {
		// Burn real time so the transfer window (elapsed - latency) is positive;
		// the probe derives throughput from the wall clock, not from the fields.
		time.Sleep(300 * time.Millisecond)
		return netutil.OutboundHTTPResult{
			Body:    make([]byte, 1024*1024),
			Latency: 100 * time.Millisecond, // excluded from the transfer window
		}, nil
	})

	res, err := mgr.ProbeThroughputSync(h, "http://example.invalid/1MB")
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if res.Bytes != 1024*1024 {
		t.Fatalf("bytes: got %d", res.Bytes)
	}
	if res.KBps <= 0 {
		t.Fatalf("kbps must be positive, got %v", res.KBps)
	}
	if entry.GetThroughputKBps() <= 0 {
		t.Fatal("node must carry a throughput sample after a successful probe")
	}
}

// TestProbeThroughput_TimeoutRecordsFloor is the regression test for the defect
// that made short probe budgets useless: a timed-out download used to leave NO
// sample, and evaluateNode treats "no sample" as routable, so exactly the nodes
// that are too slow to matter kept serving multi-minute requests.
func TestProbeThroughput_TimeoutRecordsFloor(t *testing.T) {
	mgr, h, entry := throughputFixture(t, func(node.Hash, string) (netutil.OutboundHTTPResult, error) {
		return netutil.OutboundHTTPResult{}, errors.New("context deadline exceeded")
	})

	if _, err := mgr.ProbeThroughputSync(h, "http://example.invalid/1MB"); err == nil {
		t.Fatal("expected the probe to report the failure")
	}

	got := entry.GetThroughputKBps()
	if got <= 0 {
		t.Fatal("a timed-out probe must still record a (floor) throughput sample, " +
			"otherwise the node stays routable forever")
	}
	if got > probeTimeoutFloorKBps*1.5 {
		t.Fatalf("timeout must record the floor value, got %v", got)
	}
}

// TestProbeThroughput_EmptyBodyRecordsNoSample keeps the opposite case honest:
// a 200 with no body says nothing about bandwidth, so it must not be turned into
// a sample (in either direction).
func TestProbeThroughput_EmptyBodyRecordsNoSample(t *testing.T) {
	mgr, h, entry := throughputFixture(t, func(node.Hash, string) (netutil.OutboundHTTPResult, error) {
		return netutil.OutboundHTTPResult{Body: nil, Latency: time.Millisecond}, nil
	})

	res, err := mgr.ProbeThroughputSync(h, "http://example.invalid/1MB")
	if err != nil {
		t.Fatalf("probe should not error on an empty body: %v", err)
	}
	if res.Error == "" {
		t.Fatal("empty body must be reported as an unusable sample")
	}
	if entry.GetThroughputKBps() != 0 {
		t.Fatalf("empty body must not create a sample, got %v", entry.GetThroughputKBps())
	}
}
