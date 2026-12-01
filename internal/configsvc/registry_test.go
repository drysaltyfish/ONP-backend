package configsvc

import (
	"encoding/json"
	"testing"
)

// The registry is the contract for every configuration key: type, default,
// bounds and whether a tenant may override it.
func TestRegistryDefaults(t *testing.T) {
	r := NewRegistry()
	cases := []struct {
		key  string
		want any
	}{
		{"limit.app_count", int64(200)},
		{"limit.table_count", int64(50)},
		{"limit.field_count", int64(200)},
		{"limit.record_count", int64(1_000_000)},
		{"limit.text_length", int64(100_000)},
		{"limit.option_count", int64(2_000)},
		{"limit.batch_size", int64(1_000)},
		{"limit.page_size", int64(1_000)},
		{"limit.view_count", int64(50)},
		{"limit.collab_connections", int64(500)},
		{"limit.rate_tenant", int64(100)},
		{"limit.rate_user", int64(20)},
		{"limit.import_file_bytes", int64(52_428_800)},
		{"limit.import_rows", int64(100_000)},
		{"limit.convert_rows", int64(100_000)},
		{"limit.convert_batch", int64(1_000)},
		{"limit.mentions_per_comment", int64(50)},
		{"collab.message_bytes", int64(65_536)},
		{"collab.inbound_per_second", int64(50)},
		{"collab.queue_messages", int64(256)},
		{"collab.queue_bytes", int64(1_048_576)},
		{"collab.snapshot_chunk_records", int64(1_000)},
		{"collab.resume_max_ops", int64(10_000)},
		{"collab.retention_hours", int64(168)},
		{"audit.retention_days", int64(180)},
		{"history.retention_days", int64(180)},
		{"request.timeout_seconds", int64(30)},
		{"app.create_policy", "all_members"},
		{"jobs.workers", int64(2)},
		{"jobs.tenant_concurrency", int64(1)},
		{"search.model", ""},
		{"feature.ai", false},
		{"feature.workflow", false},
		{"feature.dashboard", false},
		{"feature.public_form", false},
		{"feature.spreadsheet_io", false},
	}
	for _, c := range cases {
		spec, ok := r.Spec(c.key)
		if !ok {
			t.Fatalf("key %q is not registered", c.key)
		}
		if spec.Default != c.want {
			t.Fatalf("default of %q = %#v, want %#v", c.key, spec.Default, c.want)
		}
	}
	if got, want := len(r.Keys()), len(cases); got != want {
		t.Fatalf("registered keys = %d, want %d", got, want)
	}
}

func TestRegistryRejectsUnknownKey(t *testing.T) {
	r := NewRegistry()
	if _, err := r.Normalize("nope.key", json.Number("1")); err == nil {
		t.Fatal("unknown key accepted")
	}
}

func TestRegistryNormalizesValues(t *testing.T) {
	r := NewRegistry()
	ok := []struct {
		key  string
		in   any
		want any
	}{
		{"limit.table_count", json.Number("7"), int64(7)},
		{"limit.table_count", float64(7), int64(7)},
		{"limit.table_count", 7, int64(7)},
		{"limit.table_count", int64(7), int64(7)},
		{"app.create_policy", "tenant_admins", "tenant_admins"},
		{"search.model", "gse/v1.3.1.765+dict/embedded+rules/1", "gse/v1.3.1.765+dict/embedded+rules/1"},
		{"feature.ai", true, true},
	}
	for _, c := range ok {
		got, err := r.Normalize(c.key, c.in)
		if err != nil {
			t.Fatalf("normalize %q %#v: %v", c.key, c.in, err)
		}
		if got != c.want {
			t.Fatalf("normalize %q %#v = %#v, want %#v", c.key, c.in, got, c.want)
		}
	}
	bad := []struct {
		key string
		in  any
	}{
		{"limit.table_count", "7"},
		{"limit.table_count", 7.5},
		{"limit.table_count", true},
		{"limit.table_count", json.Number("0")},
		{"limit.table_count", json.Number("1001")},
		{"limit.page_size", json.Number("1001")},
		{"app.create_policy", "everyone"},
		{"app.create_policy", true},
		{"feature.ai", "true"},
		{"limit.table_count", nil},
	}
	for _, c := range bad {
		if _, err := r.Normalize(c.key, c.in); err == nil {
			t.Fatalf("normalize %q %#v should fail", c.key, c.in)
		}
	}
}

func TestRegistryTenantOverridePolicy(t *testing.T) {
	r := NewRegistry()
	for _, key := range []string{"limit.app_count", "collab.message_bytes", "app.create_policy"} {
		spec, _ := r.Spec(key)
		if !spec.TenantOverridable {
			t.Fatalf("%q should be tenant overridable", key)
		}
	}
	for _, key := range []string{"feature.ai", "audit.retention_days", "request.timeout_seconds"} {
		spec, _ := r.Spec(key)
		if spec.TenantOverridable {
			t.Fatalf("%q must not be tenant overridable", key)
		}
	}
}

func TestFeatureNames(t *testing.T) {
	r := NewRegistry()
	want := []string{"ai", "workflow", "dashboard", "public_form", "spreadsheet_io"}
	got := r.FeatureNames()
	if len(got) != len(want) {
		t.Fatalf("features = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("features = %v, want %v", got, want)
		}
	}
	if key := FeatureKey("ai"); key != "feature.ai" {
		t.Fatalf("FeatureKey(ai) = %q", key)
	}
}
