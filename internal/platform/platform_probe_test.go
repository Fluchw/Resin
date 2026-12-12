package platform

import (
	"net/netip"
	"testing"
	"time"

	"github.com/Resinat/Resin/internal/model"
	"github.com/Resinat/Resin/internal/node"
	"github.com/Resinat/Resin/internal/testutil"
)

// modelPlatformForProbe builds a model.Platform carrying only the probe fields
// plus whatever else the codec needs to produce a runtime Platform.
func modelPlatformForProbe(enabled bool, probeURL, method string, maxFailures int) model.Platform {
	mp := model.Platform{}
	mp.ProbeEnabled = enabled
	mp.ProbeURL = probeURL
	mp.ProbeMethod = method
	mp.ProbeMaxFailures = maxFailures
	return mp
}

// newProbeTestPlatforms builds a Platform whose failure store is private to the
// test, so parallel tests cannot observe each other's counters.
func newProbeTestPlatform(id string, cfg ProbeConfig) *Platform {
	p := NewPlatform(id, "ProbeTest", nil, nil)
	p.probeFailures = newPlatformProbeFailure()
	p.SetProbeConfig(cfg)
	return p
}

// probeTestEntry returns a node that passes conditions 0-5.
func probeTestEntry(t *testing.T, seed string, domains ...string) *node.NodeEntry {
	t.Helper()
	h := makeHash(seed)
	e := node.NewNodeEntry(h, nil, time.Now(), 16)
	e.AddSubscriptionID("sub1")
	for _, d := range domains {
		e.LatencyTable.LoadEntry(d, node.DomainLatencyStats{
			Ewma:        120 * time.Millisecond,
			LastUpdated: time.Now(),
		})
	}
	ob := testutil.NewNoopOutbound()
	e.Outbound.Store(&ob)
	e.SetEgressIP(netip.MustParseAddr("1.2.3.4"))
	return e
}

func TestProbeDomain_IsETLDPlusOne(t *testing.T) {
	// Latency keys are eTLD+1, so hostnames collapse to their registrable
	// domain. This is the contract the probe scheduler must write with.
	tests := []struct {
		probeURL string
		want     string
	}{
		{"https://gemini.google.com/app", "probe-google-com"},
		{"https://aistudio.google.com/", "probe-google-com"},
		{"https://gstatic.com/generate_204", "probe-gstatic-com"},
		{"https://www.google.co.uk/x", "probe-google-co-uk"},
		{"", ""},
	}

	for _, tt := range tests {
		p := NewPlatform("probe-domain", "ProbeTest", nil, nil)
		p.probeFailures = newPlatformProbeFailure()
		p.SetProbeConfig(ProbeConfig{Enabled: true, URL: tt.probeURL, MaxFailures: 3})

		if got := p.ProbeDomain(); got != tt.want {
			t.Fatalf("ProbeDomain(%q) = %q, want %q", tt.probeURL, got, tt.want)
		}
	}
}

func TestProbePassed_DifferentProbeURLsShareETLDPlusOneKey(t *testing.T) {
	// A latency record written for one host serves every host under the same
	// registrable domain. This documents the accepted sharing trade-off.
	p := newProbeTestPlatform("probe-shared-etld", ProbeConfig{
		Enabled:     true,
		URL:         "https://gemini.google.com/app",
		MaxFailures: 3,
	})
	e := probeTestEntry(t, `{"type":"ss","n":"probe-shared-etld"}`, "probe-google-com")

	if !p.probePassed(e) {
		t.Fatal("a record under the shared eTLD+1 must count as passed")
	}
}

func TestProbePassed_UnrelatedDomainDoesNotPass(t *testing.T) {
	p := newProbeTestPlatform("probe-unrelated", ProbeConfig{
		Enabled:     true,
		URL:         "https://gemini.google.com/app",
		MaxFailures: 3,
	})
	// gstatic.com is what the global probe typically records; it must not be
	// mistaken for the Platform's probe domain.
	e := probeTestEntry(t, `{"type":"ss","n":"probe-unrelated"}`, "gstatic.com")

	if p.probePassed(e) {
		t.Fatal("a record for an unrelated domain must not satisfy the probe")
	}
}

func TestProbePassed_DisabledPlatformIgnoresProbeState(t *testing.T) {
	p := newProbeTestPlatform("probe-disabled", ProbeConfig{Enabled: false, URL: "https://gemini.google.com/app"})
	// Node has a latency record for an unrelated domain only.
	e := probeTestEntry(t, `{"type":"ss","n":"probe-disabled"}`, "example.com")

	p.FullRebuild(func(fn func(node.Hash, *node.NodeEntry) bool) {
		fn(e.Hash, e)
	}, alwaysLookup, usGeoLookup)

	if p.View().Size() != 1 {
		t.Fatalf("disabled probe must not filter nodes: view size = %d, want 1", p.View().Size())
	}
}

func TestProbePassed_NoLatencyForProbeDomain(t *testing.T) {
	p := newProbeTestPlatform("probe-no-domain", ProbeConfig{
		Enabled:     true,
		URL:         "https://gemini.google.com/app",
		MaxFailures: 3,
	})
	// Has some latency record (passes condition 5) but not for the probe domain.
	e := probeTestEntry(t, `{"type":"ss","n":"probe-no-domain"}`, "example.com")

	p.FullRebuild(func(fn func(node.Hash, *node.NodeEntry) bool) {
		fn(e.Hash, e)
	}, alwaysLookup, usGeoLookup)

	if p.View().Size() != 0 {
		t.Fatal("node without latency for the probe domain must not be routable")
	}
	if p.probePassed(e) {
		t.Fatal("probePassed must be false without a probe-domain latency record")
	}
}

func TestProbePassed_WithLatencyForProbeDomain(t *testing.T) {
	p := newProbeTestPlatform("probe-has-domain", ProbeConfig{
		Enabled:     true,
		URL:         "https://gemini.google.com/app",
		MaxFailures: 3,
	})
	e := probeTestEntry(t, `{"type":"ss","n":"probe-has-domain"}`, p.ProbeDomain())

	p.FullRebuild(func(fn func(node.Hash, *node.NodeEntry) bool) {
		fn(e.Hash, e)
	}, alwaysLookup, usGeoLookup)

	if p.View().Size() != 1 {
		t.Fatal("node with a probe-domain latency record must be routable")
	}
	if !p.probePassed(e) {
		t.Fatal("probePassed must be true with a probe-domain latency record")
	}
}

func TestProbePassed_DomainExtractionUsesETLDPlusOne(t *testing.T) {
	// The probe URL's path must not matter; only its eTLD+1 does.
	p := newProbeTestPlatform("probe-etld", ProbeConfig{
		Enabled:     true,
		URL:         "https://gemini.google.com/app?x=1",
		MaxFailures: 3,
	})
	e := probeTestEntry(t, `{"type":"ss","n":"probe-etld"}`, p.ProbeDomain())

	if !p.probePassed(e) {
		t.Fatal("probePassed must match on the extracted eTLD+1")
	}
}

func TestProbePassed_FailureThresholdEvictsEvenWithLatencyRecord(t *testing.T) {
	p := newProbeTestPlatform("probe-threshold", ProbeConfig{
		Enabled:     true,
		URL:         "https://gemini.google.com/app",
		MaxFailures: 2,
	})
	e := probeTestEntry(t, `{"type":"ss","n":"probe-threshold"}`, p.ProbeDomain())

	if !p.probePassed(e) {
		t.Fatal("node should start routable")
	}

	p.probeFailures.Incr(p.ID, e.Hash, p.ProbeMaxFailures)
	if !p.probePassed(e) {
		t.Fatal("one failure below the threshold must not evict")
	}

	p.probeFailures.Incr(p.ID, e.Hash, p.ProbeMaxFailures)
	if p.probePassed(e) {
		t.Fatal("reaching the failure threshold must evict even with a latency record")
	}

	p.FullRebuild(func(fn func(node.Hash, *node.NodeEntry) bool) {
		fn(e.Hash, e)
	}, alwaysLookup, usGeoLookup)
	if p.View().Size() != 0 {
		t.Fatal("node over the failure threshold must be removed by FullRebuild")
	}

	// A successful probe clears the streak and the node comes back.
	p.probeFailures.Clear(p.ID, e.Hash)
	p.FullRebuild(func(fn func(node.Hash, *node.NodeEntry) bool) {
		fn(e.Hash, e)
	}, alwaysLookup, usGeoLookup)
	if p.View().Size() != 1 {
		t.Fatal("clearing the failure streak must restore routability")
	}
}

func TestProbePassed_NotifyDirtyRemovesAfterThreshold(t *testing.T) {
	p := newProbeTestPlatform("probe-notify", ProbeConfig{
		Enabled:     true,
		URL:         "https://gemini.google.com/app",
		MaxFailures: 1,
	})
	e := probeTestEntry(t, `{"type":"ss","n":"probe-notify"}`, p.ProbeDomain())

	entryStore := map[node.Hash]*node.NodeEntry{e.Hash: e}
	getEntry := func(h node.Hash) (*node.NodeEntry, bool) {
		v, ok := entryStore[h]
		return v, ok
	}

	p.NotifyDirty(e.Hash, getEntry, alwaysLookup, usGeoLookup)
	if p.View().Size() != 1 {
		t.Fatal("passing node should be added")
	}

	p.probeFailures.Incr(p.ID, e.Hash, p.ProbeMaxFailures)
	p.NotifyDirty(e.Hash, getEntry, alwaysLookup, usGeoLookup)
	if p.View().Size() != 0 {
		t.Fatal("NotifyDirty must remove a node over the failure threshold")
	}
}

func TestProbePassed_EmptyProbeURLNeverPasses(t *testing.T) {
	p := newProbeTestPlatform("probe-empty-url", ProbeConfig{
		Enabled:     true,
		URL:         "",
		MaxFailures: 3,
	})
	e := probeTestEntry(t, `{"type":"ss","n":"probe-empty-url"}`, "google.com")

	if p.probePassed(e) {
		t.Fatal("an empty probe URL must never pass")
	}
}

func TestProbePassed_NilEntryAndNilLatencyTable(t *testing.T) {
	p := newProbeTestPlatform("probe-nil", ProbeConfig{
		Enabled:     true,
		URL:         "https://gemini.google.com/app",
		MaxFailures: 3,
	})

	if p.probePassed(nil) {
		t.Fatal("nil entry must not pass")
	}

	h := makeHash(`{"type":"ss","n":"probe-nil-table"}`)
	e := node.NewNodeEntry(h, nil, time.Now(), 0) // no latency table
	if p.probePassed(e) {
		t.Fatal("entry without a latency table must not pass")
	}
}

func TestSetProbeConfig_AppliesDefaults(t *testing.T) {
	p := NewPlatform("probe-defaults", "ProbeTest", nil, nil)
	p.probeFailures = newPlatformProbeFailure()
	p.SetProbeConfig(ProbeConfig{Enabled: true, URL: "  https://gemini.google.com/app  "})

	if p.ProbeMethod != "GET" {
		t.Fatalf("ProbeMethod = %q, want GET", p.ProbeMethod)
	}
	if p.ProbeMaxFailures != DefaultProbeMaxFailures {
		t.Fatalf("ProbeMaxFailures = %d, want %d", p.ProbeMaxFailures, DefaultProbeMaxFailures)
	}
	if p.ProbeURL != "https://gemini.google.com/app" {
		t.Fatalf("ProbeURL = %q, want trimmed URL", p.ProbeURL)
	}
}

func TestSetProbeConfig_NormalizesMethodAndCopiesCodeLists(t *testing.T) {
	p := NewPlatform("probe-normalize", "ProbeTest", nil, nil)
	p.probeFailures = newPlatformProbeFailure()

	allow := []int{200}
	deny := []int{403, 302}
	p.SetProbeConfig(ProbeConfig{
		Enabled:     true,
		URL:         "https://gemini.google.com/app",
		Method:      "post",
		MaxFailures: 5,
		CodeAllow:   allow,
		CodeDeny:    deny,
	})

	if p.ProbeMethod != "POST" {
		t.Fatalf("ProbeMethod = %q, want POST", p.ProbeMethod)
	}
	if p.ProbeMaxFailures != 5 {
		t.Fatalf("ProbeMaxFailures = %d, want 5", p.ProbeMaxFailures)
	}

	// Mutating the caller's slice must not affect the Platform's copy.
	allow[0] = 418
	if p.ProbeCodeAllow[0] != 200 {
		t.Fatal("ProbeCodeAllow must be copied, not aliased")
	}
}

func TestSetProbeConfig_ClearsExistingFailures(t *testing.T) {
	p := newProbeTestPlatform("probe-reset", ProbeConfig{
		Enabled:     true,
		URL:         "https://gemini.google.com/app",
		MaxFailures: 3,
	})
	h := makeHash(`{"type":"ss","n":"probe-reset"}`)

	p.probeFailures.Incr(p.ID, h, p.ProbeMaxFailures)
	p.probeFailures.Incr(p.ID, h, p.ProbeMaxFailures)
	if p.ProbeFailures(h) != 2 {
		t.Fatalf("setup: expected 2 failures, got %d", p.ProbeFailures(h))
	}

	p.SetProbeConfig(ProbeConfig{
		Enabled:     true,
		URL:         "https://gemini.google.com/app",
		MaxFailures: 3,
	})
	if got := p.ProbeFailures(h); got != 0 {
		t.Fatalf("reconfiguring must clear the failure streak, got %d", got)
	}
}

func TestProbeConfigFromModel(t *testing.T) {
	tests := []struct {
		name        string
		enabled     bool
		url         string
		method      string
		maxFailures int
		wantEnabled bool
		wantMethod  string
		wantMax     int
	}{
		{
			name:    "defaults applied",
			enabled: true, url: "https://gemini.google.com/app", method: "", maxFailures: 0,
			wantEnabled: true, wantMethod: "GET", wantMax: DefaultProbeMaxFailures,
		},
		{
			name:    "explicit values preserved",
			enabled: true, url: "https://gemini.google.com/app", method: "post", maxFailures: 7,
			wantEnabled: true, wantMethod: "POST", wantMax: 7,
		},
		{
			name:    "enabled without URL is downgraded to disabled",
			enabled: true, url: "   ", method: "GET", maxFailures: 3,
			wantEnabled: false, wantMethod: "GET", wantMax: 3,
		},
		{
			name:    "disabled stays disabled",
			enabled: false, url: "https://gemini.google.com/app", method: "GET", maxFailures: 3,
			wantEnabled: false, wantMethod: "GET", wantMax: 3,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := ProbeConfigFromModel(modelPlatformForProbe(
				tt.enabled, tt.url, tt.method, tt.maxFailures,
			))
			if cfg.Enabled != tt.wantEnabled {
				t.Fatalf("Enabled = %v, want %v", cfg.Enabled, tt.wantEnabled)
			}
			if cfg.Method != tt.wantMethod {
				t.Fatalf("Method = %q, want %q", cfg.Method, tt.wantMethod)
			}
			if cfg.MaxFailures != tt.wantMax {
				t.Fatalf("MaxFailures = %d, want %d", cfg.MaxFailures, tt.wantMax)
			}
		})
	}
}

func TestBuildFromModel_RestoresProbeConfig(t *testing.T) {
	mp := modelPlatformForProbe(true, "https://gemini.google.com/app", "POST", 4)
	mp.ID = "probe-build-from-model"
	mp.Name = "ProbeFromModel"
	mp.ReverseProxyMissAction = string(ReverseProxyMissActionTreatAsEmpty)
	mp.ReverseProxyEmptyAccountBehavior = string(ReverseProxyEmptyAccountBehaviorRandom)

	p, err := BuildFromModel(mp)
	if err != nil {
		t.Fatalf("BuildFromModel error: %v", err)
	}

	if !p.ProbeEnabled {
		t.Fatal("probe config must survive the startup load path")
	}
	if p.ProbeURL != "https://gemini.google.com/app" {
		t.Fatalf("ProbeURL = %q", p.ProbeURL)
	}
	if p.ProbeMethod != "POST" {
		t.Fatalf("ProbeMethod = %q", p.ProbeMethod)
	}
	if p.ProbeMaxFailures != 4 {
		t.Fatalf("ProbeMaxFailures = %d", p.ProbeMaxFailures)
	}
}
