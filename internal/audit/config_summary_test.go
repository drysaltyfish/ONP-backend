package audit_test

import (
	"reflect"
	"testing"

	"github.com/bitnp/onp-backend/internal/audit"
)

// The configuration actions keep a metadata-shaped summary: the whitelist
// admits the scope facts and one details map that carries the concrete
// configuration key/value pairs. Anything else stays out, so the whitelist
// keeps acting as the backstop for unlisted and sensitive members.
func TestConfigActionSummariesKeepTheDetailsMap(t *testing.T) {
	reg := audit.DefaultRegistry()
	details := map[string]any{"limit.batch_size": 500}
	for _, action := range []string{"config.write", "config.update", "config.rollback"} {
		_, after, err := reg.Summarize(action, nil, map[string]any{
			"scope":        "global",
			"scope_id":     "",
			"changed_keys": []string{"limit.batch_size"},
			"version":      int64(7),
			"details":      details,
			// Unlisted and sensitive members must not reach the row even
			// though the caller supplied them.
			"unlisted": "drop me",
			"secret":   "drop me too",
			"password": "hunter2",
		})
		if err != nil {
			t.Fatalf("summarize %s: %v", action, err)
		}
		m, ok := after.(map[string]any)
		if !ok {
			t.Fatalf("%s after = %#v, want a map", action, after)
		}
		want := map[string]any{
			"scope":        "global",
			"scope_id":     "",
			"changed_keys": []string{"limit.batch_size"},
			"version":      int64(7),
			"details":      details,
		}
		if !reflect.DeepEqual(m, want) {
			t.Fatalf("%s after = %#v, want %#v", action, m, want)
		}
	}
}

// A write that changes nothing still records the metadata it does know: the
// scope facts and an empty details map, never a NULL row.
func TestConfigActionSummaryWithoutChangesKeepsMetadata(t *testing.T) {
	reg := audit.DefaultRegistry()
	before, after, err := reg.Summarize("config.write", map[string]any{
		"scope": "tenant", "scope_id": "tenant-1", "changed_keys": []string{},
		"version": int64(1), "details": map[string]any{},
	}, nil)
	if err != nil {
		t.Fatalf("summarize: %v", err)
	}
	if after != nil {
		t.Fatalf("empty after = %#v, want nil", after)
	}
	m, ok := before.(map[string]any)
	if !ok {
		t.Fatalf("before = %#v, want a map", before)
	}
	if m["scope_id"] != "tenant-1" {
		t.Fatalf("scope_id = %#v, want tenant-1", m["scope_id"])
	}
	if _, ok := m["details"]; !ok {
		t.Fatalf("before lost details: %#v", m)
	}
}
