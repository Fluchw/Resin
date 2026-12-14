package service

import (
	"fmt"
	"strings"
	"time"

	"github.com/Resinat/Resin/internal/netutil"
	"github.com/Resinat/Resin/internal/platform"
)

// ------------------------------------------------------------------
// Platform-level secondary probe: request/response plumbing + validation.
//
// A Platform may configure a secondary probe: after the global probe has
// filtered the node pool, each candidate node is probed once more against a
// Platform-specific URL, and only nodes that pass stay routable for that
// Platform. ProbeEnabled defaults to false, in which case every code path here
// is a no-op and pre-feature behavior is preserved exactly.
// ------------------------------------------------------------------

const (
	// defaultPlatformProbeMaxFailures mirrors platform.DefaultProbeMaxFailures so
	// request validation reports the same effective default the runtime uses.
	defaultPlatformProbeMaxFailures = platform.DefaultProbeMaxFailures

	// minPlatformProbeInterval bounds an explicitly configured probe interval.
	// Rationale: the probe runs per routable node per Platform, so a very small
	// interval turns into a request storm against the probe target. Ten seconds
	// is the smallest value that still permits a fast smoke test.
	minPlatformProbeInterval = 10 * time.Second
)

// PlatformProbeFields carries the probe part of a Platform create/patch request.
//
// probe_interval is the human-readable duration ("30m") required by the API
// contract; the persisted form is ProbeIntervalNs (0 = follow the global
// interval). Pointers distinguish "absent" from "explicitly zero" on PATCH.
type PlatformProbeFields struct {
	ProbeEnabled     *bool   `json:"probe_enabled"`
	ProbeURL         *string `json:"probe_url"`
	ProbeMethod      *string `json:"probe_method"`
	ProbeBody        *string `json:"probe_body"`
	ProbeInterval    *string `json:"probe_interval"`
	ProbeMaxFailures *int    `json:"probe_max_failures"`
	ProbeCodeAllow   *[]int  `json:"probe_code_allow"`
	ProbeCodeDeny    *[]int  `json:"probe_code_deny"`

	// MaxLatencyMs sets the Platform latency threshold in milliseconds.
	// 0 disables it; negative values are rejected.
	MaxLatencyMs *int `json:"max_latency_ms"`

	// MinThroughputKBps sets the downstream throughput floor in KB/s.
	// 0 disables it; negative values are rejected.
	MinThroughputKBps *int `json:"min_throughput_kbps"`
}

// applyProbeFields overlays the non-nil request probe fields onto cfg.
func applyProbeFields(cfg *platformConfig, req PlatformProbeFields) *ServiceError {
	if cfg == nil {
		return invalidArg("platform config is required")
	}
	if req.ProbeEnabled != nil {
		cfg.ProbeEnabled = *req.ProbeEnabled
	}
	if req.ProbeURL != nil {
		cfg.ProbeURL = *req.ProbeURL
	}
	if req.ProbeMethod != nil {
		cfg.ProbeMethod = *req.ProbeMethod
	}
	if req.ProbeBody != nil {
		cfg.ProbeBody = *req.ProbeBody
	}
	if req.ProbeInterval != nil {
		ns, verr := parseProbeInterval(*req.ProbeInterval)
		if verr != nil {
			return verr
		}
		cfg.ProbeIntervalNs = ns
	}
	if req.ProbeMaxFailures != nil {
		cfg.ProbeMaxFailures = *req.ProbeMaxFailures
	}
	if req.ProbeCodeAllow != nil {
		cfg.ProbeCodeAllow = append([]int(nil), (*req.ProbeCodeAllow)...)
	}
	if req.ProbeCodeDeny != nil {
		cfg.ProbeCodeDeny = append([]int(nil), (*req.ProbeCodeDeny)...)
	}
	if req.MaxLatencyMs != nil {
		if *req.MaxLatencyMs < 0 {
			return invalidArg("max_latency_ms: must be >= 0 (0 disables the threshold)")
		}
		cfg.MaxLatencyMs = *req.MaxLatencyMs
	}
	if req.MinThroughputKBps != nil {
		if *req.MinThroughputKBps < 0 {
			return invalidArg("min_throughput_kbps: must be >= 0 (0 disables the floor)")
		}
		cfg.MinThroughputKBps = *req.MinThroughputKBps
	}
	return nil
}

// validatePlatformProbeConfig enforces the documented probe semantics.
//
// probe_method and probe_max_failures stay lenient on purpose: the persistence
// layer already normalizes an empty method to GET and a non-positive failure
// threshold to the default, so the service layer only rejects input that could
// never be persisted faithfully.
func validatePlatformProbeConfig(cfg *platformConfig) *ServiceError {
	if cfg == nil {
		return invalidArg("platform config is required")
	}

	cfg.ProbeURL = strings.TrimSpace(cfg.ProbeURL)
	cfg.ProbeMethod = normalizeProbeMethod(cfg.ProbeMethod)

	if cfg.ProbeMaxFailures < 0 {
		return invalidArg("probe_max_failures: must be >= 0")
	}
	if cfg.ProbeMaxFailures == 0 {
		cfg.ProbeMaxFailures = defaultPlatformProbeMaxFailures
	}

	if cfg.ProbeIntervalNs < 0 {
		return invalidArg("probe_interval: must be >= 0")
	}
	if cfg.ProbeIntervalNs > 0 && cfg.ProbeIntervalNs < int64(minPlatformProbeInterval) {
		return invalidArg(fmt.Sprintf(
			"probe_interval: must be 0 (follow global) or >= %s",
			minPlatformProbeInterval,
		))
	}

	if err := validateProbeCodeList("probe_code_allow", cfg.ProbeCodeAllow); err != nil {
		return err
	}
	if err := validateProbeCodeList("probe_code_deny", cfg.ProbeCodeDeny); err != nil {
		return err
	}

	// A disabled probe keeps its stored configuration so the operator can
	// re-enable it later, but that configuration must still be valid: persisting
	// a broken URL would only move the failure from write time to probe time.
	if cfg.ProbeURL != "" {
		normalized, verr := normalizeProbeURL(cfg.ProbeURL)
		if verr != nil {
			return verr
		}
		cfg.ProbeURL = normalized
	}

	if cfg.ProbeEnabled && cfg.ProbeMethod != "GET" && cfg.ProbeMethod != "POST" {
		return invalidArg("probe_method: must be GET or POST")
	}
	if cfg.ProbeEnabled && cfg.ProbeURL == "" {
		return invalidArg("probe_url: required when probe_enabled is true")
	}
	return nil
}

func validateProbeCodeList(field string, codes []int) *ServiceError {
	for i, code := range codes {
		if code < 100 || code > 599 {
			return invalidArg(fmt.Sprintf("%s[%d]: must be an HTTP status code (100-599)", field, i))
		}
	}
	return nil
}

// normalizeProbeURL requires an absolute http/https URL whose host yields a
// probe domain. The whole "passed" marker is stored per domain in the node
// latency table, so a URL without a resolvable domain could never be recorded
// and would silently evict every node from the Platform.
func normalizeProbeURL(raw string) (string, *ServiceError) {
	u, verr := parseHTTPAbsoluteURL("probe_url", raw)
	if verr != nil {
		return "", verr
	}
	if u.Hostname() == "" {
		return "", invalidArg("probe_url: must include a host")
	}
	if netutil.ExtractDomain(raw) == "" {
		return "", invalidArg("probe_url: host must map to a probe domain")
	}
	return u.String(), nil
}

// normalizeProbeMethod maps an empty method to GET, which is the documented
// default. Any other value is returned uppercased for the caller to validate.
func normalizeProbeMethod(method string) string {
	method = strings.ToUpper(strings.TrimSpace(method))
	if method == "" {
		return "GET"
	}
	return method
}

// parseProbeInterval converts the human-readable form into nanoseconds.
// "" and "0" both mean "follow the global probe interval".
func parseProbeInterval(raw string) (int64, *ServiceError) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, invalidArg("probe_interval: " + err.Error())
	}
	return int64(d), nil
}

// probeIntervalString renders the stored nanoseconds in the human-readable form
// used by the API ("30m"), keeping "0s" for "follow the global interval".
func probeIntervalString(ns int64) string {
	return time.Duration(ns).String()
}

// probeConfigToRuntime converts the configured probe fields into the runtime
// platform configuration. It reuses platform.ProbeConfigFromModel so the write
// path and the startup path (platform.BuildFromModel) cannot drift apart on
// defaults or on "configured URL-less probe means disabled".
func (cfg platformConfig) probeConfigToRuntime() platform.ProbeConfig {
	return platform.ProbeConfigFromModel(cfg.toModel("", 0))
}

// effectiveProbeMaxFailures normalizes the failure threshold the same way the
// runtime and persistence layers do: <= 0 means the documented default of 3.
func effectiveProbeMaxFailures(v int) int {
	if v <= 0 {
		return defaultPlatformProbeMaxFailures
	}
	return v
}

// probeFieldsFromPatch extracts the probe-related fields of a PATCH body.
//
// Only the fields actually present end up non-nil, so a PATCH that touches an
// unrelated setting never resets the probe configuration to zero values.
func probeFieldsFromPatch(patch mergePatch) (PlatformProbeFields, *ServiceError) {
	var out PlatformProbeFields

	if v, ok, err := patch.optionalBool("probe_enabled"); err != nil {
		return out, err
	} else if ok {
		out.ProbeEnabled = &v
	}
	if v, ok, err := patch.optionalString("probe_url"); err != nil {
		return out, err
	} else if ok {
		out.ProbeURL = &v
	}
	if v, ok, err := patch.optionalString("probe_method"); err != nil {
		return out, err
	} else if ok {
		out.ProbeMethod = &v
	}
	if v, ok, err := patch.optionalString("probe_body"); err != nil {
		return out, err
	} else if ok {
		out.ProbeBody = &v
	}
	if v, ok, err := patch.optionalString("probe_interval"); err != nil {
		return out, err
	} else if ok {
		out.ProbeInterval = &v
	}
	if v, ok, err := patch.optionalInt("probe_max_failures"); err != nil {
		return out, err
	} else if ok {
		out.ProbeMaxFailures = &v
	}
	if v, ok, err := patch.optionalIntSlice("probe_code_allow"); err != nil {
		return out, err
	} else if ok {
		out.ProbeCodeAllow = &v
	}
	if v, ok, err := patch.optionalIntSlice("probe_code_deny"); err != nil {
		return out, err
	} else if ok {
		out.ProbeCodeDeny = &v
	}
	if v, ok, err := patch.optionalInt("max_latency_ms"); err != nil {
		return out, err
	} else if ok {
		out.MaxLatencyMs = &v
	}
	if v, ok, err := patch.optionalInt("min_throughput_kbps"); err != nil {
		return out, err
	} else if ok {
		out.MinThroughputKBps = &v
	}
	return out, nil
}
