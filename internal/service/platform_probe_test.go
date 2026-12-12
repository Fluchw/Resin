package service

import (
	"net/netip"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Resinat/Resin/internal/config"
	"github.com/Resinat/Resin/internal/model"
	"github.com/Resinat/Resin/internal/node"
	"github.com/Resinat/Resin/internal/platform"
	"github.com/Resinat/Resin/internal/proxy"
	"github.com/Resinat/Resin/internal/state"
	"github.com/Resinat/Resin/internal/subscription"
	"github.com/Resinat/Resin/internal/testutil"
	"github.com/Resinat/Resin/internal/topology"
)

// probeScanFixture is a ControlPlaneService wired with a real (in-memory-free)
// state engine so Platform persistence and the topology pool behave exactly as
// they do in production.
type probeScanFixture struct {
	cp        *ControlPlaneService
	hashes    []node.Hash
	enqueued  []string
	enqueueMu chan struct{}
}

func newProbeScanFixture(t *testing.T) *probeScanFixture {
	t.Helper()

	root := t.TempDir()
	engine, closer, err := state.PersistenceBootstrap(
		filepath.Join(root, "state"),
		filepath.Join(root, "cache"),
	)
	if err != nil {
		t.Fatalf("PersistenceBootstrap: %v", err)
	}
	t.Cleanup(func() { _ = closer.Close() })

	runtimeCfg := &atomic.Pointer[config.RuntimeConfig]{}
	def := config.NewDefaultRuntimeConfig()
	def.MaxLatencyTestInterval = config.Duration(time.Hour)
	runtimeCfg.Store(def)

	subMgr := topology.NewSubscriptionManager()
	sub := subscription.NewSubscription("sub-probe", "sub-probe", "https://example.com/sub", true, false)
	subMgr.Register(sub)

	pool := topology.NewGlobalNodePool(topology.PoolConfig{
		SubLookup:              subMgr.Lookup,
		GeoLookup:              func(netip.Addr) string { return "us" },
		MaxLatencyTableEntries: 16,
		MaxConsecutiveFailures: func() int { return 3 },
		LatencyDecayWindow:     func() time.Duration { return 10 * time.Minute },
	})

	cp := &ControlPlaneService{
		Engine:     engine,
		Pool:       pool,
		SubMgr:     subMgr,
		RuntimeCfg: runtimeCfg,
		MatcherRuntime: proxy.NewAccountMatcherRuntime(nil),
		EnvCfg: &config.EnvConfig{
			DefaultPlatformStickyTTL:                        30 * time.Minute,
			DefaultPlatformRegexFilters:                     []string{},
			DefaultPlatformRegionFilters:                    []string{},
			DefaultPlatformReverseProxyMissAction:           "TREAT_AS_EMPTY",
			DefaultPlatformReverseProxyEmptyAccountBehavior: "ACCOUNT_HEADER_RULE",
			DefaultPlatformReverseProxyFixedAccountHeader:   "Authorization",
			DefaultPlatformAllocationPolicy:                 "BALANCED",
		},
	}

	fx := &probeScanFixture{cp: cp}

	// Two routable candidate nodes: outbound ready, egress IP known, healthy.
	for i := 0; i < 2; i++ {
		raw := []byte(`{"type":"ss","server":"10.0.0.` + string(rune('1'+i)) + `","port":443}`)
		h := node.HashFromRawOptions(raw)
		pool.AddNodeFromSub(h, raw, sub.ID)
		sub.ManagedNodes().StoreNode(h, subscription.ManagedNode{Tags: []string{"all"}})
		entry, ok := pool.GetEntry(h)
		if !ok {
			t.Fatalf("node %d missing from pool", i)
		}
		outbound := testutil.NewNoopOutbound()
		entry.Outbound.Store(&outbound)
		entry.SetEgressIP(netip.MustParseAddr("203.0.113." + string(rune('1'+i))))
		// Newly added subscription nodes start circuit-open and are only cleared
		// once a probe succeeds. These tests exercise the scheduler, not health
		// propagation, so mark the candidates healthy up front.
		entry.CircuitOpenSince.Store(0)
		fx.hashes = append(fx.hashes, h)
	}

	// Record enqueues instead of starting a probe worker.
	cp.platformProbeEnqueue = func(h node.Hash, platformID string) bool {
		fx.enqueued = append(fx.enqueued, platformID+"|"+h.Hex())
		return true
	}
	cp.probeScan = newPlatformProbeScanner()
	return fx
}

func (fx *probeScanFixture) registerPlatform(t *testing.T, name string, cfg platformConfig) *platform.Platform {
	t.Helper()
	id := "00000000-0000-0000-0000-00000000" + name
	plat := platform.NewConfiguredPlatform(
		id,
		cfg.Name,
		node.TagFilter{},
		cfg.RegionFilters,
		cfg.StickyTTLNs,
		cfg.ReverseProxyMissAction,
		cfg.ReverseProxyEmptyAccountBehavior,
		cfg.ReverseProxyFixedAccountHeader,
		cfg.AllocationPolicy,
		cfg.PassiveCircuitBreakerDisabled,
	)
	plat.SetProbeConfig(cfg.probeConfigToRuntime())
	fx.cp.Pool.RebuildPlatform(plat)
	fx.cp.Pool.RegisterPlatform(plat)
	return plat
}

func probeEnabledConfig(name string) platformConfig {
	return platformConfig{
		Name:                             name,
		StickyTTLNs:                      int64(30 * time.Minute),
		ReverseProxyMissAction:           "TREAT_AS_EMPTY",
		ReverseProxyEmptyAccountBehavior: "ACCOUNT_HEADER_RULE",
		ReverseProxyFixedAccountHeader:   "Authorization",
		AllocationPolicy:                 "BALANCED",
		ProbeEnabled:                     true,
		ProbeURL:                         "https://gemini.google.com/app",
		ProbeMethod:                      "GET",
		ProbeIntervalNs:                  int64(30 * time.Minute),
		ProbeMaxFailures:                 3,
		ProbeCodeAllow:                   []int{200},
	}
}

// TestScanPlatformProbes_EnqueuesCandidates asserts the scheduler enqueues one
// Platform probe per candidate node of a probe-enabled Platform, and nothing for
// a Platform with the probe disabled.
func TestScanPlatformProbes_EnqueuesCandidates(t *testing.T) {
	fx := newProbeScanFixture(t)
	enabled := fx.registerPlatform(t, "1", probeEnabledConfig("probe-on"))

	disabledCfg := probeEnabledConfig("probe-off")
	disabledCfg.ProbeEnabled = false
	disabled := fx.registerPlatform(t, "2", disabledCfg)

	fx.cp.scanPlatformProbes()

	if len(fx.enqueued) != len(fx.hashes) {
		t.Fatalf("enqueued: got %d, want %d (%v)", len(fx.enqueued), len(fx.hashes), fx.enqueued)
	}
	for _, item := range fx.enqueued {
		if item[:len(enabled.ID)] != enabled.ID {
			t.Fatalf("enqueued for wrong platform: got %q, want prefix %q", item, enabled.ID)
		}
	}
	for _, item := range fx.enqueued {
		if len(item) > len(disabled.ID) && item[:len(disabled.ID)] == disabled.ID {
			t.Fatalf("disabled platform must not be scanned: %q", item)
		}
	}
}

// TestScanPlatformProbes_IntervalGate asserts a second immediate scan enqueues
// nothing, because the per-(platform, node) interval has not elapsed.
func TestScanPlatformProbes_IntervalGate(t *testing.T) {
	fx := newProbeScanFixture(t)
	fx.registerPlatform(t, "1", probeEnabledConfig("probe-gate"))

	fx.cp.scanPlatformProbes()
	first := len(fx.enqueued)
	if first == 0 {
		t.Fatal("first scan enqueued nothing")
	}

	fx.cp.scanPlatformProbes()
	if got := len(fx.enqueued); got != first {
		t.Fatalf("second scan must be gated by the interval: got %d enqueues, want %d", got, first)
	}
}

// TestScanPlatformProbes_ExplicitIntervalGate asserts the per-Platform interval
// overrides the global one: a 1-minute Platform is scanned again after the clock
// moves past its interval, while a 1-hour Platform is not.
func TestScanPlatformProbes_ExplicitIntervalGate(t *testing.T) {
	fx := newProbeScanFixture(t)

	fastCfg := probeEnabledConfig("probe-fast")
	fastCfg.ProbeIntervalNs = int64(time.Minute)
	slowCfg := probeEnabledConfig("probe-slow")
	slowCfg.ProbeIntervalNs = int64(time.Hour)

	fx.registerPlatform(t, "1", fastCfg)
	fx.registerPlatform(t, "2", slowCfg)

	fx.cp.scanPlatformProbes()
	first := len(fx.enqueued)
	if first != 2*len(fx.hashes) {
		t.Fatalf("first scan: got %d enqueues, want %d", first, 2*len(fx.hashes))
	}

	// Rewind the recorded enqueue times by two minutes: the fast Platform is due
	// again, the slow one is not.
	state := fx.cp.platformProbeState()
	prev := *state.lastEnqueue.Load()
	aged := make(map[string]int64, len(prev))
	for k, v := range prev {
		aged[k] = v - int64(2*time.Minute)
	}
	state.lastEnqueue.Store(&aged)

	fx.cp.scanPlatformProbes()
	if got := len(fx.enqueued) - first; got != len(fx.hashes) {
		t.Fatalf("second scan: got %d new enqueues, want %d (only the fast platform)", got, len(fx.hashes))
	}
}

// TestScanPlatformProbes_NoHookIsSafe asserts a service without the probe hook
// (feature dormant, e.g. a build whose probe layer lacks support) does not panic.
func TestScanPlatformProbes_NoHookIsSafe(t *testing.T) {
	fx := newProbeScanFixture(t)
	fx.cp.platformProbeEnqueue = nil
	fx.registerPlatform(t, "1", probeEnabledConfig("probe-nohook"))

	fx.cp.scanPlatformProbes() // must not panic
	if len(fx.enqueued) != 0 {
		t.Fatalf("enqueued without a hook: %v", fx.enqueued)
	}
}

// TestPlatformProbeConfig_PersistedAndApplied asserts the write path stores the
// probe fields and rebuilds the runtime Platform with them, so a Platform created
// through the API actually probes.
func TestPlatformProbeConfig_PersistedAndApplied(t *testing.T) {
	fx := newProbeScanFixture(t)

	created, err := fx.cp.CreatePlatform(CreatePlatformRequest{
		Name: ptrString("probe-persist"),
		PlatformProbeFields: PlatformProbeFields{
			ProbeEnabled:     ptrBool(true),
			ProbeURL:         ptrString("https://gemini.google.com/app"),
			ProbeInterval:    ptrString("15m"),
			ProbeMaxFailures: ptrInt(4),
			ProbeCodeAllow:   ptrIntSlice([]int{200}),
		},
	})
	if err != nil {
		t.Fatalf("CreatePlatform: %v", err)
	}
	if !created.ProbeEnabled || created.ProbeURL != "https://gemini.google.com/app" {
		t.Fatalf("response missing probe fields: %+v", created)
	}
	if created.ProbeInterval != "15m0s" || created.ProbeMaxFailures != 4 {
		t.Fatalf("response probe interval/threshold: %+v", created)
	}
	if created.ProbeMethod != "GET" {
		t.Fatalf("probe_method: got %q, want GET default", created.ProbeMethod)
	}

	// Persisted model must carry the fields.
	mp, err := fx.cp.Engine.GetPlatform(created.ID)
	if err != nil {
		t.Fatalf("GetPlatform: %v", err)
	}
	if !mp.ProbeEnabled || mp.ProbeURL != "https://gemini.google.com/app" ||
		mp.ProbeIntervalNs != int64(15*time.Minute) || mp.ProbeMaxFailures != 4 {
		t.Fatalf("persisted probe fields: %+v", mp)
	}

	// Runtime Platform must carry them too, otherwise nothing would be probed.
	plat, ok := fx.cp.Pool.GetPlatform(created.ID)
	if !ok || plat == nil {
		t.Fatal("platform missing from pool")
	}
	if !plat.ProbeEnabled || plat.ProbeURL != "https://gemini.google.com/app" {
		t.Fatalf("runtime platform missing probe config: enabled=%v url=%q", plat.ProbeEnabled, plat.ProbeURL)
	}
	if plat.ProbeMaxFailures != 4 || plat.ProbeIntervalNs != int64(15*time.Minute) {
		t.Fatalf("runtime probe thresholds: maxFailures=%d intervalNs=%d", plat.ProbeMaxFailures, plat.ProbeIntervalNs)
	}
}

// TestPlatformProbeConfig_UpdateTriggersReset asserts a probe-configuration
// change clears the failure streaks, so nodes evicted under the old settings get
// a fair chance instead of staying evicted forever.
func TestPlatformProbeConfig_UpdateTriggersReset(t *testing.T) {
	fx := newProbeScanFixture(t)

	created, err := fx.cp.CreatePlatform(CreatePlatformRequest{
		Name: ptrString("probe-reset"),
		PlatformProbeFields: PlatformProbeFields{
			ProbeEnabled:     ptrBool(true),
			ProbeURL:         ptrString("https://gemini.google.com/app"),
			ProbeMaxFailures: ptrInt(2),
		},
	})
	if err != nil {
		t.Fatalf("CreatePlatform: %v", err)
	}

	h := fx.hashes[0]
	// Drive the shared failure store above the threshold.
	for i := 0; i < 5; i++ {
		platform.IncrPlatformProbeFailure(created.ID, h, 2)
	}
	if got := platform.GetPlatformProbeFailure(created.ID, h); got == 0 {
		t.Fatalf("failure counter was not populated: got %d", got)
	}

	if _, err := fx.cp.UpdatePlatform(created.ID, []byte(`{"probe_interval":"45m"}`)); err != nil {
		t.Fatalf("UpdatePlatform: %v", err)
	}

	if got := platform.GetPlatformProbeFailure(created.ID, h); got != 0 {
		t.Fatalf("probe config change must clear failure streaks: got %d, want 0", got)
	}

	plat, ok := fx.cp.Pool.GetPlatform(created.ID)
	if !ok {
		t.Fatal("platform missing from pool after update")
	}
	if plat.ProbeIntervalNs != int64(45*time.Minute) {
		t.Fatalf("runtime interval after update: got %d", plat.ProbeIntervalNs)
	}
}

// TestPlatformProbeConfig_DisabledPlatformKeepsConfig asserts disabling the probe
// preserves the stored URL so it can be re-enabled without retyping it.
func TestPlatformProbeConfig_DisabledPlatformKeepsConfig(t *testing.T) {
	fx := newProbeScanFixture(t)

	created, err := fx.cp.CreatePlatform(CreatePlatformRequest{
		Name: ptrString("probe-keep"),
		PlatformProbeFields: PlatformProbeFields{
			ProbeEnabled: ptrBool(true),
			ProbeURL:     ptrString("https://gemini.google.com/app"),
		},
	})
	if err != nil {
		t.Fatalf("CreatePlatform: %v", err)
	}

	updated, err := fx.cp.UpdatePlatform(created.ID, []byte(`{"probe_enabled":false}`))
	if err != nil {
		t.Fatalf("UpdatePlatform: %v", err)
	}
	if updated.ProbeEnabled {
		t.Fatal("probe should be disabled")
	}
	if updated.ProbeURL != "https://gemini.google.com/app" {
		t.Fatalf("probe_url must be preserved: got %q", updated.ProbeURL)
	}
}

// TestPlatformProbeConfig_SurvivesRestart asserts the persisted fields rebuild
// into a runtime Platform with the probe enabled (BuildFromModel path).
func TestPlatformProbeConfig_SurvivesRestart(t *testing.T) {
	fx := newProbeScanFixture(t)

	created, err := fx.cp.CreatePlatform(CreatePlatformRequest{
		Name: ptrString("probe-restart"),
		PlatformProbeFields: PlatformProbeFields{
			ProbeEnabled:     ptrBool(true),
			ProbeURL:         ptrString("https://gemini.google.com/app"),
			ProbeInterval:    ptrString("20m"),
			ProbeMaxFailures: ptrInt(6),
			ProbeCodeDeny:    ptrIntSlice([]int{403, 302}),
		},
	})
	if err != nil {
		t.Fatalf("CreatePlatform: %v", err)
	}

	mp, err := fx.cp.Engine.GetPlatform(created.ID)
	if err != nil {
		t.Fatalf("GetPlatform: %v", err)
	}

	rebuilt, err := platform.BuildFromModel(*mp)
	if err != nil {
		t.Fatalf("BuildFromModel: %v", err)
	}
	if !rebuilt.ProbeEnabled || rebuilt.ProbeURL != "https://gemini.google.com/app" {
		t.Fatalf("restart lost probe config: %+v", rebuilt)
	}
	if rebuilt.ProbeIntervalNs != int64(20*time.Minute) || rebuilt.ProbeMaxFailures != 6 {
		t.Fatalf("restart probe thresholds: intervalNs=%d maxFailures=%d",
			rebuilt.ProbeIntervalNs, rebuilt.ProbeMaxFailures)
	}
	if len(rebuilt.ProbeCodeDeny) != 2 {
		t.Fatalf("restart probe_code_deny: %v", rebuilt.ProbeCodeDeny)
	}
}

// TestProbeValidation_Semantics covers the validation helpers directly.
func TestProbeValidation_Semantics(t *testing.T) {
	base := probeEnabledConfig("validation")

	t.Run("enabled-requires-url", func(t *testing.T) {
		cfg := base
		cfg.ProbeURL = ""
		err := validatePlatformProbeConfig(&cfg)
		if err == nil || err.Code != "INVALID_ARGUMENT" {
			t.Fatalf("want INVALID_ARGUMENT, got %v", err)
		}
	})

	t.Run("bad-url", func(t *testing.T) {
		cfg := base
		cfg.ProbeURL = "not a url"
		if err := validatePlatformProbeConfig(&cfg); err == nil {
			t.Fatal("want error for invalid probe_url")
		}
	})

	t.Run("bad-method", func(t *testing.T) {
		cfg := base
		cfg.ProbeMethod = "DELETE"
		if err := validatePlatformProbeConfig(&cfg); err == nil {
			t.Fatal("want error for invalid probe_method")
		}
	})

	t.Run("empty-method-defaults-to-get", func(t *testing.T) {
		cfg := base
		cfg.ProbeMethod = ""
		if err := validatePlatformProbeConfig(&cfg); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.ProbeMethod != "GET" {
			t.Fatalf("probe_method: got %q, want GET", cfg.ProbeMethod)
		}
	})

	t.Run("max-failures-default", func(t *testing.T) {
		cfg := base
		cfg.ProbeMaxFailures = 0
		if err := validatePlatformProbeConfig(&cfg); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.ProbeMaxFailures != 3 {
			t.Fatalf("probe_max_failures: got %d, want 3", cfg.ProbeMaxFailures)
		}
	})

	t.Run("negative-max-failures", func(t *testing.T) {
		cfg := base
		cfg.ProbeMaxFailures = -1
		if err := validatePlatformProbeConfig(&cfg); err == nil {
			t.Fatal("want error for negative probe_max_failures")
		}
	})

	t.Run("disabled-keeps-valid-url", func(t *testing.T) {
		cfg := base
		cfg.ProbeEnabled = false
		cfg.ProbeURL = "https://example.com/x"
		if err := validatePlatformProbeConfig(&cfg); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("disabled-still-rejects-bad-url", func(t *testing.T) {
		cfg := base
		cfg.ProbeEnabled = false
		cfg.ProbeURL = "not a url"
		if err := validatePlatformProbeConfig(&cfg); err == nil {
			t.Fatal("want error: a bad URL must not be persisted even when disabled")
		}
	})
}

func ptrString(v string) *string { return &v }
func ptrBool(v bool) *bool       { return &v }
func ptrInt(v int) *int          { return &v }

func ptrIntSlice(v []int) *[]int { return &v }

var _ = model.Platform{}
