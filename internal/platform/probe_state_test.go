package platform

import (
	"sync"
	"testing"
)

func TestPlatformProbeFailure_IncrSaturatesAtMax(t *testing.T) {
	s := newPlatformProbeFailure()
	h := makeHash(`{"type":"ss","n":"saturate"}`)

	if got := s.Get("p1", h); got != 0 {
		t.Fatalf("fresh counter = %d, want 0", got)
	}

	want := []int{1, 2, 3, 3, 3}
	for i, w := range want {
		if got := s.Incr("p1", h, 3); got != w {
			t.Fatalf("Incr #%d = %d, want %d", i+1, got, w)
		}
	}
	if got := s.Get("p1", h); got != 3 {
		t.Fatalf("Get after saturation = %d, want 3", got)
	}
}

func TestPlatformProbeFailure_IncrDefaultsWhenMaxNonPositive(t *testing.T) {
	h := makeHash(`{"type":"ss","n":"defaults"}`)

	for _, max := range []int{0, -5} {
		s := newPlatformProbeFailure()
		for i := 1; i <= DefaultProbeMaxFailures; i++ {
			if got := s.Incr("p1", h, max); got != i {
				t.Fatalf("max=%d: Incr #%d = %d, want %d", max, i, got, i)
			}
		}
		if got := s.Incr("p1", h, max); got != DefaultProbeMaxFailures {
			t.Fatalf("max=%d: Incr past threshold = %d, want %d", max, got, DefaultProbeMaxFailures)
		}
	}
}

func TestPlatformProbeFailure_KeysAreIsolated(t *testing.T) {
	s := newPlatformProbeFailure()
	h1 := makeHash(`{"type":"ss","n":"isolate-1"}`)
	h2 := makeHash(`{"type":"ss","n":"isolate-2"}`)

	s.Incr("p1", h1, 5)
	s.Incr("p1", h1, 5)
	s.Incr("p2", h1, 5)

	if got := s.Get("p1", h1); got != 2 {
		t.Fatalf("p1/h1 = %d, want 2", got)
	}
	if got := s.Get("p2", h1); got != 1 {
		t.Fatalf("p2/h1 = %d, want 1", got)
	}
	if got := s.Get("p1", h2); got != 0 {
		t.Fatalf("p1/h2 = %d, want 0", got)
	}
}

func TestPlatformProbeFailure_ClearOnlyAffectsOneTarget(t *testing.T) {
	s := newPlatformProbeFailure()
	h1 := makeHash(`{"type":"ss","n":"clear-1"}`)
	h2 := makeHash(`{"type":"ss","n":"clear-2"}`)

	s.Incr("p1", h1, 5)
	s.Incr("p1", h2, 5)
	s.Clear("p1", h1)

	if got := s.Get("p1", h1); got != 0 {
		t.Fatalf("cleared counter = %d, want 0", got)
	}
	if got := s.Get("p1", h2); got != 1 {
		t.Fatalf("sibling counter = %d, want 1", got)
	}
}

func TestPlatformProbeFailure_ClearPlatform(t *testing.T) {
	s := newPlatformProbeFailure()
	h1 := makeHash(`{"type":"ss","n":"cp-1"}`)
	h2 := makeHash(`{"type":"ss","n":"cp-2"}`)

	s.Incr("p1", h1, 5)
	s.Incr("p1", h2, 5)
	s.Incr("p2", h1, 5)
	s.ClearPlatform("p1")

	if got := s.Size(); got != 1 {
		t.Fatalf("Size after ClearPlatform = %d, want 1", got)
	}
	if got := s.Get("p1", h1); got != 0 {
		t.Fatalf("p1/h1 after clear = %d, want 0", got)
	}
	if got := s.Get("p2", h1); got != 1 {
		t.Fatalf("p2/h1 must be untouched, got %d", got)
	}
}

func TestPlatformProbeFailure_ClearPlatformPrefixIsExact(t *testing.T) {
	// A platform ID that is a prefix of another must not be cleared by mistake.
	s := newPlatformProbeFailure()
	h := makeHash(`{"type":"ss","n":"prefix"}`)

	s.Incr("plat", h, 5)
	s.Incr("plat-2", h, 5)
	s.ClearPlatform("plat")

	if got := s.Get("plat-2", h); got != 1 {
		t.Fatalf("plat-2 counter = %d, want 1 (must not be cleared)", got)
	}
}

func TestPlatformProbeFailure_NilSafety(t *testing.T) {
	var s *platformProbeFailure
	h := makeHash(`{"type":"ss","n":"nil"}`)

	if got := s.Incr("p", h, 3); got != 0 {
		t.Fatalf("nil Incr = %d, want 0", got)
	}
	if got := s.Get("p", h); got != 0 {
		t.Fatalf("nil Get = %d, want 0", got)
	}
	s.Clear("p", h)         // must not panic
	s.ClearPlatform("p")    // must not panic
	if got := s.Size(); got != 0 {
		t.Fatalf("nil Size = %d, want 0", got)
	}
}

func TestPlatformProbeFailure_ConcurrentIncr(t *testing.T) {
	s := newPlatformProbeFailure()
	h := makeHash(`{"type":"ss","n":"concurrent"}`)

	const goroutines = 16
	const perGoroutine = 100

	var wg sync.WaitGroup
	wg.Add(goroutines)
	for i := 0; i < goroutines; i++ {
		go func() {
			defer wg.Done()
			for j := 0; j < perGoroutine; j++ {
				s.Incr("p1", h, goroutines*perGoroutine)
			}
		}()
	}
	wg.Wait()

	if got := s.Get("p1", h); got != goroutines*perGoroutine {
		t.Fatalf("concurrent Incr total = %d, want %d", got, goroutines*perGoroutine)
	}
}

func TestPackageLevelProbeFailureHelpers(t *testing.T) {
	h := makeHash(`{"type":"ss","n":"pkg-helpers"}`)
	platformID := "00000000-0000-0000-0000-00000000abcd"
	t.Cleanup(func() { ClearPlatformProbeFailures(platformID) })

	if got := IncrPlatformProbeFailure(platformID, h, 2); got != 1 {
		t.Fatalf("first Incr = %d, want 1", got)
	}
	if got := IncrPlatformProbeFailure(platformID, h, 2); got != 2 {
		t.Fatalf("second Incr = %d, want 2", got)
	}
	if got := GetPlatformProbeFailure(platformID, h); got != 2 {
		t.Fatalf("Get = %d, want 2", got)
	}

	ClearPlatformProbeFailure(platformID, h)
	if got := GetPlatformProbeFailure(platformID, h); got != 0 {
		t.Fatalf("after per-node clear = %d, want 0", got)
	}

	IncrPlatformProbeFailure(platformID, h, 2)
	ClearPlatformProbeFailures(platformID)
	if got := GetPlatformProbeFailure(platformID, h); got != 0 {
		t.Fatalf("after platform clear = %d, want 0", got)
	}
}
