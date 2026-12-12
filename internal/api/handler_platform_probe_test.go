package api

import (
	"net/http"
	"testing"
)

// TestAPIContract_PlatformProbeFields covers the API surface of the
// Platform-level secondary probe:
//
//   - probe_enabled/probe_url/... are accepted on create (this is the exact
//     request shape that used to fail with an unknown-field error),
//   - the response echoes every probe field,
//   - PATCH accepts probe-only patches and leaves untouched fields alone,
//   - invalid probe settings are rejected with INVALID_ARGUMENT instead of
//     being silently persisted.
func TestAPIContract_PlatformProbeFields(t *testing.T) {
	srv, _, _ := newControlPlaneTestServer(t)

	rec := doJSONRequest(t, srv, http.MethodPost, "/api/v1/platforms", map[string]any{
		"name":               "probe-gemini",
		"probe_enabled":      true,
		"probe_url":          "https://gemini.google.com/app",
		"probe_method":       "get",
		"probe_interval":     "30m",
		"probe_max_failures": 5,
		"probe_code_allow":   []int{200},
		"probe_code_deny":    []int{403, 429, 302},
	}, true)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status: got %d, want %d, body=%s", rec.Code, http.StatusCreated, rec.Body.String())
	}
	body := decodeJSONMap(t, rec)

	if body["probe_enabled"] != true {
		t.Fatalf("probe_enabled: got %v, want true", body["probe_enabled"])
	}
	if body["probe_url"] != "https://gemini.google.com/app" {
		t.Fatalf("probe_url: got %v", body["probe_url"])
	}
	if body["probe_method"] != "GET" {
		t.Fatalf("probe_method: got %v, want GET (normalized)", body["probe_method"])
	}
	if body["probe_interval"] != "30m0s" {
		t.Fatalf("probe_interval: got %v, want 30m0s", body["probe_interval"])
	}
	if body["probe_max_failures"] != float64(5) {
		t.Fatalf("probe_max_failures: got %v, want 5", body["probe_max_failures"])
	}
	if body["probe_code_allow"] == nil {
		t.Fatalf("probe_code_allow missing from response: body=%s", rec.Body.String())
	}
	if body["probe_code_deny"] == nil {
		t.Fatalf("probe_code_deny missing from response: body=%s", rec.Body.String())
	}

	platformID, _ := body["id"].(string)
	if platformID == "" {
		t.Fatalf("create platform missing id: body=%s", rec.Body.String())
	}

	// GET must round-trip the stored settings.
	rec = doJSONRequest(t, srv, http.MethodGet, "/api/v1/platforms/"+platformID, nil, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("get status: got %d, body=%s", rec.Code, rec.Body.String())
	}
	body = decodeJSONMap(t, rec)
	if body["probe_enabled"] != true || body["probe_url"] != "https://gemini.google.com/app" {
		t.Fatalf("get did not round-trip probe settings: body=%s", rec.Body.String())
	}
	if body["probe_interval"] != "30m0s" {
		t.Fatalf("get probe_interval: got %v, want 30m0s", body["probe_interval"])
	}

	// A probe-only PATCH must not disturb unrelated settings.
	rec = doJSONRequest(t, srv, http.MethodPatch, "/api/v1/platforms/"+platformID, map[string]any{
		"probe_max_failures": 7,
		"probe_code_allow":   []int{200, 400},
	}, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch status: got %d, want %d, body=%s", rec.Code, http.StatusOK, rec.Body.String())
	}
	body = decodeJSONMap(t, rec)
	if body["probe_max_failures"] != float64(7) {
		t.Fatalf("patch probe_max_failures: got %v, want 7", body["probe_max_failures"])
	}
	if body["probe_enabled"] != true {
		t.Fatalf("patch must not disable the probe: got %v", body["probe_enabled"])
	}
	if body["probe_url"] != "https://gemini.google.com/app" {
		t.Fatalf("patch must not clear probe_url: got %v", body["probe_url"])
	}
	allow, _ := body["probe_code_allow"].([]any)
	if len(allow) != 2 {
		t.Fatalf("patch probe_code_allow: got %v, want [200 400]", body["probe_code_allow"])
	}

	// Disabling the probe keeps the stored configuration for later re-use.
	rec = doJSONRequest(t, srv, http.MethodPatch, "/api/v1/platforms/"+platformID, map[string]any{
		"probe_enabled": false,
	}, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("disable status: got %d, body=%s", rec.Code, rec.Body.String())
	}
	body = decodeJSONMap(t, rec)
	if body["probe_enabled"] != false {
		t.Fatalf("disable probe_enabled: got %v", body["probe_enabled"])
	}
	if body["probe_url"] != "https://gemini.google.com/app" {
		t.Fatalf("disable must keep probe_url: got %v", body["probe_url"])
	}
}

// TestAPIContract_PlatformProbeDefaults asserts the documented defaults: a
// Platform created without probe fields is disabled, uses GET and the default
// failure threshold, and reports "0s" for the follow-global interval.
func TestAPIContract_PlatformProbeDefaults(t *testing.T) {
	srv, _, _ := newControlPlaneTestServer(t)

	rec := doJSONRequest(t, srv, http.MethodPost, "/api/v1/platforms", map[string]any{
		"name": "probe-defaults",
	}, true)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status: got %d, body=%s", rec.Code, rec.Body.String())
	}
	body := decodeJSONMap(t, rec)

	if body["probe_enabled"] != false {
		t.Fatalf("probe_enabled default: got %v, want false", body["probe_enabled"])
	}
	if body["probe_method"] != "GET" {
		t.Fatalf("probe_method default: got %v, want GET", body["probe_method"])
	}
	if body["probe_interval"] != "0s" {
		t.Fatalf("probe_interval default: got %v, want 0s", body["probe_interval"])
	}
	if body["probe_max_failures"] != float64(3) {
		t.Fatalf("probe_max_failures default: got %v, want 3", body["probe_max_failures"])
	}
}

// TestAPIContract_PlatformProbeValidation covers every rejection path.
func TestAPIContract_PlatformProbeValidation(t *testing.T) {
	srv, _, _ := newControlPlaneTestServer(t)

	cases := []struct {
		name string
		body map[string]any
	}{
		{
			name: "enabled-without-url",
			body: map[string]any{"probe_enabled": true},
		},
		{
			name: "invalid-url",
			body: map[string]any{"probe_enabled": true, "probe_url": "not-a-url"},
		},
		{
			name: "non-http-scheme",
			body: map[string]any{"probe_enabled": true, "probe_url": "ftp://example.com/x"},
		},
		{
			name: "bad-method",
			body: map[string]any{
				"probe_enabled": true,
				"probe_url":     "https://example.com/x",
				"probe_method":  "DELETE",
			},
		},
		{
			name: "negative-max-failures",
			body: map[string]any{"probe_max_failures": -1},
		},
		{
			name: "code-out-of-range",
			body: map[string]any{"probe_code_allow": []int{999}},
		},
		{
			name: "bad-interval",
			body: map[string]any{"probe_interval": "thirty-minutes"},
		},
		{
			name: "interval-too-small",
			body: map[string]any{
				"probe_enabled":  true,
				"probe_url":      "https://example.com/x",
				"probe_interval": "1s",
			},
		},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := map[string]any{"name": "probe-invalid-" + tc.name}
			for k, v := range tc.body {
				body[k] = v
			}
			rec := doJSONRequest(t, srv, http.MethodPost, "/api/v1/platforms", body, true)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("case %d (%s) status: got %d, want %d, body=%s",
					i, tc.name, rec.Code, http.StatusBadRequest, rec.Body.String())
			}
			assertErrorCode(t, rec, "INVALID_ARGUMENT")
		})
	}
}

// TestAPIContract_PlatformProbeUnknownFieldStillRejected guards the strict
// decoder: adding probe fields must not turn unknown fields into silent no-ops.
func TestAPIContract_PlatformProbeUnknownFieldStillRejected(t *testing.T) {
	srv, _, _ := newControlPlaneTestServer(t)

	rec := doJSONRequest(t, srv, http.MethodPost, "/api/v1/platforms", map[string]any{
		"name":            "probe-unknown-field",
		"probe_expect_codes": []int{200},
	}, true)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown probe field status: got %d, want %d, body=%s",
			rec.Code, http.StatusBadRequest, rec.Body.String())
	}
	assertErrorCode(t, rec, "INVALID_ARGUMENT")
}

// TestAPIContract_PlatformProbePatchUnknownField mirrors the create check for
// PATCH, whose allowed-field set is a separate map.
func TestAPIContract_PlatformProbePatchUnknownField(t *testing.T) {
	srv, _, _ := newControlPlaneTestServer(t)
	platformID := mustCreatePlatform(t, srv, "probe-patch-unknown")

	rec := doJSONRequest(t, srv, http.MethodPatch, "/api/v1/platforms/"+platformID, map[string]any{
		"probe_status": 200,
	}, true)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("patch unknown field status: got %d, want %d, body=%s",
			rec.Code, http.StatusBadRequest, rec.Body.String())
	}
	assertErrorCode(t, rec, "INVALID_ARGUMENT")
}
