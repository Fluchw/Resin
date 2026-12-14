package state

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/Resinat/Resin/internal/model"
)

// platformProbeColumnsList is the authoritative column list added by migration 000012.
var platformProbeColumnsList = []string{
	"probe_enabled",
	"probe_url",
	"probe_method",
	"probe_body",
	"probe_interval_ns",
	"probe_max_failures",
	"probe_code_allow_json",
	"probe_code_deny_json",
}

// TestMigrateStateDB_AddsPlatformProbeColumns simulates a real 11 -> 12 upgrade:
// build a schema at version 11 (probe columns absent, one platform already
// stored), then re-run the migrator and assert the new columns appear with the
// documented zero-impact defaults while the existing row is preserved.
func TestMigrateStateDB_AddsPlatformProbeColumns(t *testing.T) {
	dir := t.TempDir()
	db, err := OpenDB(dir + "/state.db")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// Start from a fully migrated DB, then roll the probe columns back so the
	// schema matches the pre-000012 shape.
	if err := MigrateStateDB(db); err != nil {
		t.Fatalf("initial MigrateStateDB: %v", err)
	}
	repo := newStateRepo(db)
	if err := repo.UpsertPlatform(model.Platform{
		ID: "legacy", Name: "Legacy", StickyTTLNs: 1,
		RegexFilters: []string{}, RegionFilters: []string{},
		ReverseProxyMissAction: "TREAT_AS_EMPTY", AllocationPolicy: "BALANCED",
		UpdatedAtNs: 1,
	}); err != nil {
		t.Fatalf("seed legacy platform: %v", err)
	}
	down, err := migrationsFS.ReadFile(stateMigrationsPath + "/000012_platform_probe.down.sql")
	if err != nil {
		t.Fatalf("read down migration: %v", err)
	}
	if _, err := db.Exec(string(down)); err != nil {
		t.Fatalf("roll back probe columns: %v", err)
	}
	// 000013 also ran during the initial migrate, so its column must be removed
	// too: replaying from v11 would otherwise hit "duplicate column name".
	for _, col := range []string{"min_throughput_kbps", "max_latency_ms"} {
		if _, err := db.Exec(`ALTER TABLE platforms DROP COLUMN ` + col); err != nil {
			t.Fatalf("drop platforms.%s: %v", col, err)
		}
	}
	if _, err := db.Exec(`UPDATE schema_migrations SET version = ?, dirty = 0`, stateVersionSubscriptionDefaultRouting); err != nil {
		t.Fatalf("pin schema version to 11: %v", err)
	}

	// The upgrade under test.
	if err := MigrateStateDB(db); err != nil {
		t.Fatalf("MigrateStateDB on v11 schema: %v", err)
	}

	for _, col := range platformProbeColumnsList {
		ok, err := hasTableColumn(db, "platforms", col)
		if err != nil {
			t.Fatalf("inspect platforms.%s: %v", col, err)
		}
		if !ok {
			t.Fatalf("expected migrated column platforms.%s", col)
		}
	}

	// The pre-existing row must receive the documented zero-impact defaults.
	var (
		probeEnabled     int
		probeURL         string
		probeMethod      string
		probeBody        string
		probeIntervalNs  int64
		probeMaxFailures int
		allowJSON        string
		denyJSON         string
	)
	if err := db.QueryRow(`SELECT probe_enabled, probe_url, probe_method, probe_body,
			probe_interval_ns, probe_max_failures, probe_code_allow_json, probe_code_deny_json
			FROM platforms WHERE id = 'legacy'`).Scan(
		&probeEnabled, &probeURL, &probeMethod, &probeBody,
		&probeIntervalNs, &probeMaxFailures, &allowJSON, &denyJSON,
	); err != nil {
		t.Fatalf("read probe defaults (row must survive upgrade): %v", err)
	}
	if probeEnabled != 0 {
		t.Fatalf("probe_enabled default: got %d, want 0 (zero-impact)", probeEnabled)
	}
	if probeURL != "" || probeBody != "" {
		t.Fatalf("probe_url/probe_body default: got %q/%q, want empty", probeURL, probeBody)
	}
	if probeMethod != "GET" {
		t.Fatalf("probe_method default: got %q, want GET", probeMethod)
	}
	if probeIntervalNs != 0 {
		t.Fatalf("probe_interval_ns default: got %d, want 0", probeIntervalNs)
	}
	if probeMaxFailures != 3 {
		t.Fatalf("probe_max_failures default: got %d, want 3", probeMaxFailures)
	}
	if allowJSON != "[]" || denyJSON != "[]" {
		t.Fatalf("code allow/deny default: got %q/%q, want []/[]", allowJSON, denyJSON)
	}

	var version int
	var dirty bool
	if err := db.QueryRow("SELECT version, dirty FROM schema_migrations LIMIT 1").Scan(&version, &dirty); err != nil {
		t.Fatalf("read schema_migrations: %v", err)
	}
	if dirty {
		t.Fatal("schema_migrations dirty=true")
	}
	if version != stateLatestVersion {
		t.Fatalf("schema_migrations version: got %d, want %d", version, stateLatestVersion)
	}
	// The probe migration is no longer the newest one (000013 adds
	// max_latency_ms), so assert ordering instead of equality.
	if stateVersionPlatformProbe >= stateLatestVersion {
		t.Fatalf("stateVersionPlatformProbe: got %d, want < %d", stateVersionPlatformProbe, stateLatestVersion)
	}
}

// TestPlatformProbeDownMigrationDropsColumns proves the down migration actually
// runs on this SQLite build (ALTER TABLE ... DROP COLUMN needs SQLite >= 3.35),
// instead of silently relying on the documented version requirement.
func TestPlatformProbeDownMigrationDropsColumns(t *testing.T) {
	dir := t.TempDir()
	db, err := OpenDB(dir + "/state.db")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	if err := MigrateStateDB(db); err != nil {
		t.Fatalf("MigrateStateDB: %v", err)
	}
	// Seed a row that holds real values so DROP COLUMN has data to discard.
	repo := newStateRepo(db)
	if err := repo.UpsertPlatform(model.Platform{
		ID: "p1", Name: "P1", StickyTTLNs: 1,
		ReverseProxyMissAction: "TREAT_AS_EMPTY", AllocationPolicy: "BALANCED",
		ProbeEnabled: true, ProbeURL: "https://gemini.google.com/app",
		ProbeCodeAllow: []int{200}, UpdatedAtNs: time.Now().UnixNano(),
	}); err != nil {
		t.Fatalf("seed platform: %v", err)
	}

	down, err := migrationsFS.ReadFile(stateMigrationsPath + "/000012_platform_probe.down.sql")
	if err != nil {
		t.Fatalf("read down migration: %v", err)
	}
	if _, err := db.Exec(string(down)); err != nil {
		t.Fatalf("apply down migration: %v", err)
	}

	for _, col := range platformProbeColumnsList {
		ok, err := hasTableColumn(db, "platforms", col)
		if err != nil {
			t.Fatalf("inspect platforms.%s: %v", col, err)
		}
		if ok {
			t.Fatalf("expected dropped column platforms.%s after down migration", col)
		}
	}
	// Pre-probe columns and data must survive the downgrade.
	if ok, err := hasTableColumn(db, "platforms", "passive_circuit_breaker_disabled"); err != nil || !ok {
		t.Fatalf("expected column passive_circuit_breaker_disabled to survive, ok=%v err=%v", ok, err)
	}
	var name string
	if err := db.QueryRow(`SELECT name FROM platforms WHERE id = 'p1'`).Scan(&name); err != nil {
		t.Fatalf("row should survive down migration: %v", err)
	}
	if name != "P1" {
		t.Fatalf("platform name after down migration: got %q, want P1", name)
	}

	// Re-applying the up migration must restore the columns, proving the pair is
	// idempotent with respect to schema shape (fresh DBs and downgraded DBs alike).
	up, err := migrationsFS.ReadFile(stateMigrationsPath + "/000012_platform_probe.up.sql")
	if err != nil {
		t.Fatalf("read up migration: %v", err)
	}
	if _, err := db.Exec(string(up)); err != nil {
		t.Fatalf("re-apply up migration: %v", err)
	}
	for _, col := range platformProbeColumnsList {
		if ok, err := hasTableColumn(db, "platforms", col); err != nil || !ok {
			t.Fatalf("expected column platforms.%s after re-up, ok=%v err=%v", col, ok, err)
		}
	}
}

func TestStateRepo_PlatformProbe_RoundTrip(t *testing.T) {
	repo := newTestStateRepo(t)
	now := time.Now().UnixNano()

	p := model.Platform{
		ID: "plat-probe", Name: "Probe", StickyTTLNs: 1000,
		RegexFilters: []string{}, RegionFilters: []string{},
		ReverseProxyMissAction: "TREAT_AS_EMPTY", AllocationPolicy: "BALANCED",
		ProbeEnabled:     true,
		ProbeURL:         "https://gemini.google.com/app",
		ProbeMethod:      "POST",
		ProbeBody:        `{"model":"x"}`,
		ProbeIntervalNs:  int64(30 * time.Minute),
		ProbeMaxFailures: 5,
		ProbeCodeAllow:   []int{200, 400},
		ProbeCodeDeny:    []int{302, 403},
		UpdatedAtNs:      now,
	}
	if err := repo.UpsertPlatform(p); err != nil {
		t.Fatal(err)
	}

	got, err := repo.GetPlatform("plat-probe")
	if err != nil {
		t.Fatal(err)
	}
	if !got.ProbeEnabled {
		t.Fatal("probe_enabled did not round-trip")
	}
	if got.ProbeURL != p.ProbeURL {
		t.Fatalf("probe_url: got %q, want %q", got.ProbeURL, p.ProbeURL)
	}
	if got.ProbeMethod != "POST" {
		t.Fatalf("probe_method: got %q, want POST", got.ProbeMethod)
	}
	if got.ProbeBody != p.ProbeBody {
		t.Fatalf("probe_body: got %q, want %q", got.ProbeBody, p.ProbeBody)
	}
	if got.ProbeIntervalNs != p.ProbeIntervalNs {
		t.Fatalf("probe_interval_ns: got %d, want %d", got.ProbeIntervalNs, p.ProbeIntervalNs)
	}
	if got.ProbeMaxFailures != 5 {
		t.Fatalf("probe_max_failures: got %d, want 5", got.ProbeMaxFailures)
	}
	if !equalIntSlices(got.ProbeCodeAllow, []int{200, 400}) {
		t.Fatalf("probe_code_allow: got %v, want [200 400]", got.ProbeCodeAllow)
	}
	if !equalIntSlices(got.ProbeCodeDeny, []int{302, 403}) {
		t.Fatalf("probe_code_deny: got %v, want [302 403]", got.ProbeCodeDeny)
	}

	list, err := repo.ListPlatforms()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 {
		t.Fatalf("list len: got %d, want 1", len(list))
	}
	if !list[0].ProbeEnabled || list[0].ProbeURL != p.ProbeURL ||
		!equalIntSlices(list[0].ProbeCodeAllow, []int{200, 400}) ||
		!equalIntSlices(list[0].ProbeCodeDeny, []int{302, 403}) {
		t.Fatalf("ListPlatforms probe fields mismatch: %+v", list[0])
	}
}

func TestStateRepo_PlatformProbe_DefaultsNormalized(t *testing.T) {
	repo := newTestStateRepo(t)
	now := time.Now().UnixNano()

	// Empty method and unset max-failures must be persisted as the documented
	// defaults, so downstream readers never need to special-case zero values.
	if err := repo.UpsertPlatform(model.Platform{
		ID: "plat-defaults", Name: "Defaults", StickyTTLNs: 1,
		RegexFilters: []string{}, RegionFilters: []string{},
		ReverseProxyMissAction: "TREAT_AS_EMPTY", AllocationPolicy: "BALANCED",
		ProbeEnabled: false,
		UpdatedAtNs:  now,
	}); err != nil {
		t.Fatal(err)
	}

	got, err := repo.GetPlatform("plat-defaults")
	if err != nil {
		t.Fatal(err)
	}
	if got.ProbeEnabled {
		t.Fatal("probe_enabled must default to false")
	}
	if got.ProbeMethod != "GET" {
		t.Fatalf("probe_method: got %q, want GET", got.ProbeMethod)
	}
	if got.ProbeMaxFailures != 3 {
		t.Fatalf("probe_max_failures: got %d, want 3", got.ProbeMaxFailures)
	}
	if got.ProbeCodeAllow == nil || got.ProbeCodeDeny == nil {
		t.Fatalf("allow/deny must decode to empty non-nil slices, got %#v/%#v",
			got.ProbeCodeAllow, got.ProbeCodeDeny)
	}
	if len(got.ProbeCodeAllow) != 0 || len(got.ProbeCodeDeny) != 0 {
		t.Fatalf("allow/deny must be empty, got %v/%v", got.ProbeCodeAllow, got.ProbeCodeDeny)
	}

	// Lower-case method input is canonicalized to upper case.
	if err := repo.UpsertPlatform(model.Platform{
		ID: "plat-lower", Name: "Lower", StickyTTLNs: 1,
		RegexFilters: []string{}, RegionFilters: []string{},
		ReverseProxyMissAction: "TREAT_AS_EMPTY", AllocationPolicy: "BALANCED",
		ProbeMethod: "  post ", UpdatedAtNs: now,
	}); err != nil {
		t.Fatal(err)
	}
	got, err = repo.GetPlatform("plat-lower")
	if err != nil {
		t.Fatal(err)
	}
	if got.ProbeMethod != "POST" {
		t.Fatalf("probe_method normalization: got %q, want POST", got.ProbeMethod)
	}
}

func TestStateRepo_PlatformProbe_UpdateDisablesAndClears(t *testing.T) {
	repo := newTestStateRepo(t)
	now := time.Now().UnixNano()

	base := model.Platform{
		ID: "plat-toggle", Name: "Toggle", StickyTTLNs: 1,
		RegexFilters: []string{}, RegionFilters: []string{},
		ReverseProxyMissAction: "TREAT_AS_EMPTY", AllocationPolicy: "BALANCED",
		ProbeEnabled: true, ProbeURL: "https://gemini.google.com/app",
		ProbeMethod: "POST", ProbeBody: `{}`, ProbeIntervalNs: 60,
		ProbeMaxFailures: 2, ProbeCodeAllow: []int{200}, ProbeCodeDeny: []int{403},
		UpdatedAtNs: now,
	}
	if err := repo.UpsertPlatform(base); err != nil {
		t.Fatal(err)
	}

	// Turning the probe off must persist alongside cleared allow/deny lists
	// rather than leaving stale probe state behind.
	base.ProbeEnabled = false
	base.ProbeCodeAllow = nil
	base.ProbeCodeDeny = nil
	base.UpdatedAtNs = now + 1
	if err := repo.UpsertPlatform(base); err != nil {
		t.Fatal(err)
	}

	got, err := repo.GetPlatform("plat-toggle")
	if err != nil {
		t.Fatal(err)
	}
	if got.ProbeEnabled {
		t.Fatal("probe_enabled should be false after update")
	}
	if len(got.ProbeCodeAllow) != 0 || len(got.ProbeCodeDeny) != 0 {
		t.Fatalf("allow/deny should be cleared, got %v/%v", got.ProbeCodeAllow, got.ProbeCodeDeny)
	}
	if got.ProbeURL != base.ProbeURL {
		t.Fatalf("probe_url should be retained: got %q", got.ProbeURL)
	}

	// Deleting the platform must not leave anything that confuses the next read.
	if err := repo.DeletePlatform("plat-toggle"); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.GetPlatform("plat-toggle"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound after delete, got %v", err)
	}
}

func TestPlatformProbeJSONFieldNames(t *testing.T) {
	// The API/UI contract depends on these exact snake_case JSON keys.
	raw, err := json.Marshal(model.Platform{
		ProbeEnabled:     true,
		ProbeURL:         "u",
		ProbeMethod:      "GET",
		ProbeBody:        "b",
		ProbeIntervalNs:  1,
		ProbeMaxFailures: 3,
		ProbeCodeAllow:   []int{200},
		ProbeCodeDeny:    []int{403},
	})
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{
		"probe_enabled", "probe_url", "probe_method", "probe_body",
		"probe_interval_ns", "probe_max_failures", "probe_code_allow", "probe_code_deny",
	} {
		if _, ok := decoded[key]; !ok {
			t.Fatalf("missing JSON key %q in %s", key, raw)
		}
	}
}

func equalIntSlices(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
