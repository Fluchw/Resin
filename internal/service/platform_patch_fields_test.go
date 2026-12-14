package service

import (
	"reflect"
	"strings"
	"testing"
)

// TestPlatformPatchAllowedFieldsCoverResponse guards the seam that is easy to
// miss when adding a Platform setting: a field can exist on the response, the
// request struct, and the persistence layer, yet still be rejected by PATCH as
// "read-only or unknown" if platformPatchAllowedFields is not updated. That
// failure only shows up at runtime (it did, for max_latency_ms), so assert the
// two lists cannot drift.
func TestPlatformPatchAllowedFieldsCoverResponse(t *testing.T) {
	// Fields that are intentionally read-only on the response.
	readOnly := map[string]bool{
		"id":                  true,
		"routable_node_count": true,
		"updated_at":          true,
	}

	typ := reflect.TypeOf(PlatformResponse{})
	for i := 0; i < typ.NumField(); i++ {
		f := typ.Field(i)
		if !f.IsExported() {
			continue
		}
		name := f.Tag.Get("json")
		if idx := strings.Index(name, ","); idx >= 0 {
			name = name[:idx]
		}
		if name == "" || name == "-" {
			continue
		}
		if readOnly[name] {
			continue
		}
		if !platformPatchAllowedFields[name] {
			t.Errorf("response field %q is not in platformPatchAllowedFields, so PATCH rejects it", name)
		}
	}
}

// TestPlatformPatchAllowedFieldsAreReal asserts the whitelist contains no stale
// names: a rename that misses the whitelist silently keeps accepting the old key.
func TestPlatformPatchAllowedFieldsAreReal(t *testing.T) {
	known := map[string]bool{}
	typ := reflect.TypeOf(PlatformResponse{})
	for i := 0; i < typ.NumField(); i++ {
		f := typ.Field(i)
		if !f.IsExported() {
			continue
		}
		name := f.Tag.Get("json")
		if idx := strings.Index(name, ","); idx >= 0 {
			name = name[:idx]
		}
		if name != "" && name != "-" {
			known[name] = true
		}
	}
	for name := range platformPatchAllowedFields {
		if !known[name] {
			t.Errorf("platformPatchAllowedFields has %q, which is not a PlatformResponse field", name)
		}
	}
}
