package proxy

import (
	"testing"
	"time"
)

// TestThroughputKBpsReadsLiveClock guards the bug where throughputKBps read
// l.log.DurationNs: that field is only written by finish(), which runs after the
// passive-feedback hooks, so the sample was always 0 and the Platform
// throughput floor could never take effect (silently, since 0 means "no sample"
// and such nodes are kept).
func TestThroughputKBpsReadsLiveClock(t *testing.T) {
	lc := newRequestLifecycle(nil, nil, ProxyTypeForward, false)
	lc.startedAt = time.Now().Add(-2 * time.Second) // 2s elapsed
	lc.firstByteDurationNs.Store(int64(500 * time.Millisecond))
	lc.log.IngressBytes = 1024 * 1024 // 1 MiB

	got := lc.throughputKBps()
	// 1 MiB over ~1.5s of transfer => ~682 KB/s.
	if got < 500 || got > 900 {
		t.Fatalf("throughputKBps: got %.1f KB/s, want ~682", got)
	}
}

// TestThroughputKBpsRejectsUnmeasurable pins the cases that must NOT produce a
// sample; feeding any of these into the EWMA would corrupt a node's estimate.
func TestThroughputKBpsRejectsUnmeasurable(t *testing.T) {
	cases := []struct {
		name      string
		ingress   int64
		elapsed   time.Duration
		firstByte time.Duration
	}{
		{"no body", 0, 2 * time.Second, 500 * time.Millisecond},
		{"no first byte", 1024, 2 * time.Second, 0},
		{"transfer window too short", 1024, 10 * time.Millisecond, 8 * time.Millisecond},
		{"first byte after total", 1024, time.Second, 2 * time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lc := newRequestLifecycle(nil, nil, ProxyTypeForward, false)
			lc.startedAt = time.Now().Add(-tc.elapsed)
			lc.firstByteDurationNs.Store(int64(tc.firstByte))
			lc.log.IngressBytes = tc.ingress
			if got := lc.throughputKBps(); got != 0 {
				t.Fatalf("throughputKBps: got %.1f, want 0", got)
			}
		})
	}
}
