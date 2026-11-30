package audit_test

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/audit"
	"gopkg.in/yaml.v3"
)

func openAPIDoc(t *testing.T) map[string]any {
	t.Helper()
	raw, err := os.ReadFile("../../docs/api/openapi.yaml")
	if err != nil {
		t.Fatalf("read openapi: %v", err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parse openapi: %v", err)
	}
	return doc
}

func dig(t *testing.T, root any, path ...string) any {
	t.Helper()
	current := root
	for _, key := range path {
		obj, ok := current.(map[string]any)
		if !ok {
			t.Fatalf("path %v: %q is not an object (got %T)", path, key, current)
		}
		current = obj[key]
	}
	return current
}

func TestOpenAPIAuditContract(t *testing.T) {
	doc := openAPIDoc(t)
	paths := dig(t, doc, "paths").(map[string]any)
	for _, path := range []string{
		"/admin/audit", "/admin/audit/export", "/admin/audit/exports",
		"/admin/alerts", "/admin/alerts/{alert_id}:ack",
	} {
		if _, ok := paths[path]; !ok {
			t.Fatalf("openapi is missing path %q", path)
		}
	}

	// The synchronous export is documented as a CSV GET and caps map to 422.
	export := dig(t, doc, "paths", "/admin/audit/export", "get").(map[string]any)
	if _, ok := dig(t, export, "responses", "200", "content").(map[string]any)["text/csv"]; !ok {
		t.Fatalf("export 200 must document text/csv: %v", export["responses"])
	}
	limited := dig(t, export, "responses", "422")
	if ref, _ := limited.(map[string]any)["$ref"].(string); ref != "#/components/responses/Unprocessable" {
		t.Fatalf("export 422 = %v", limited)
	}

	// The asynchronous export stays documented but M1 does not mount it.
	asynchronous := dig(t, doc, "paths", "/admin/audit/exports", "post").(map[string]any)
	if summary, _ := asynchronous["summary"].(string); summary == "" {
		t.Fatal("async export must keep its documented summary")
	}

	// Both list endpoints accept offset and cursor paging and limit.
	for _, path := range []string{"/admin/audit", "/admin/alerts"} {
		params, _ := dig(t, doc, "paths", path, "get", "parameters").([]any)
		names := map[string]bool{}
		for _, param := range params {
			item, _ := param.(map[string]any)
			if name, ok := item["name"].(string); ok {
				names[name] = true
			}
			if ref, ok := item["$ref"].(string); ok {
				names[ref] = true
			}
		}
		for _, expected := range []string{
			"#/components/parameters/Limit",
			"#/components/parameters/Offset",
			"#/components/parameters/Cursor",
		} {
			if !names[expected] {
				t.Fatalf("%s is missing parameter %q", path, expected)
			}
		}
	}
}

func TestOpenAPISchemasMatchImplementation(t *testing.T) {
	doc := openAPIDoc(t)
	assertFieldsDocumented := func(schemaName string, value any) {
		t.Helper()
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatalf("marshal %s: %v", schemaName, err)
		}
		var fields map[string]any
		if err := json.Unmarshal(raw, &fields); err != nil {
			t.Fatalf("unmarshal %s: %v", schemaName, err)
		}
		properties, ok := dig(t, doc, "components", "schemas", schemaName, "properties").(map[string]any)
		if !ok {
			t.Fatalf("schema %s has no properties", schemaName)
		}
		for field := range fields {
			if _, ok := properties[field]; !ok {
				t.Fatalf("%s field %q is not documented", schemaName, field)
			}
		}
	}

	ack := time.Date(2025, 3, 1, 9, 0, 0, 0, time.UTC)
	assertFieldsDocumented("AuditEntry", audit.Entry{
		ID: "id", TenantID: "tenant-a", ActorID: "u1", Action: "group.create",
		ResourceType: "group", ResourceID: "g1", Before: json.RawMessage(`{"name":"a"}`),
		After: json.RawMessage(`{"name":"b"}`), RequestID: "req-1", At: ack,
	})
	assertFieldsDocumented("Alert", audit.AlertEntry{
		ID: "id", TenantID: "tenant-a", Level: "error", Source: "audit.write_failed",
		Summary: "failed", Context: json.RawMessage(`{"k":"v"}`), Count: 2,
		FirstSeenAt: ack, LastSeenAt: ack, CreatedAt: ack, Acknowledged: true,
		AcknowledgedAt: &ack, AcknowledgedBy: "admin-1",
	})
}
