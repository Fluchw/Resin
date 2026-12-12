package service

import (
	"testing"
	"time"

	"github.com/Resinat/Resin/internal/probe"
	"github.com/Resinat/Resin/internal/topology"
)

// TestWirePlatformProbeScan_RealProbeManager asserts the wiring really reaches a
// production *probe.ProbeManager (not a degraded optional-interface branch).
func TestWirePlatformProbeScan_RealProbeManager(t *testing.T) {
	fx := newProbeScanFixture(t)
	pm := probe.NewProbeManager(probe.ProbeConfig{
		Pool:           fx.cp.Pool,
		Concurrency:    1,
		QueueCapacity:  8,
		MaxLatencyTestInterval: func() time.Duration { return time.Hour },
	})
	fx.cp.ProbeMgr = pm

	if !fx.cp.WirePlatformProbeScan() {
		t.Fatal("WirePlatformProbeScan returned false against a real *probe.ProbeManager")
	}
	if fx.cp.platformProbeEnqueue == nil {
		t.Fatal("WirePlatformProbeScan did not install the enqueue hook")
	}

	// The resolver must resolve only probe-enabled Platforms.
	plat := fx.registerPlatform(t, "1", probeEnabledConfig("wire-on"))
	spec, ok := fx.cp.LookupPlatformProbe(plat.ID)
	if !ok || spec.URL != "https://gemini.google.com/app" {
		t.Fatalf("LookupPlatformProbe: ok=%v spec=%+v", ok, spec)
	}
	if spec.Method != "GET" || spec.MaxFailures != 3 || len(spec.CodeAllow) != 1 {
		t.Fatalf("LookupPlatformProbe must carry the full spec: %+v", spec)
	}

	// A disabled Platform must not resolve: its queued tasks then no-op.
	disabledCfg := probeEnabledConfig("wire-off")
	disabledCfg.ProbeEnabled = false
	offPlat := fx.registerPlatform(t, "2", disabledCfg)
	if _, ok := fx.cp.LookupPlatformProbe(offPlat.ID); ok {
		t.Fatal("LookupPlatformProbe must report false for a probe-disabled platform")
	}
	if _, ok := fx.cp.LookupPlatformProbe("does-not-exist"); ok {
		t.Fatal("LookupPlatformProbe must report false for an unknown platform")
	}
}

var _ = topology.PoolConfig{}
