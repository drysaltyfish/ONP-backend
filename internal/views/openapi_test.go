package views_test

import (
	"os"
	"testing"

	"gopkg.in/yaml.v3"
)

// openAPI loads the contract document.
func openAPI(t *testing.T) map[string]any {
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

func objectAt(t *testing.T, root any, path ...string) map[string]any {
	t.Helper()
	current := root
	for _, key := range path {
		obj, ok := current.(map[string]any)
		if !ok {
			t.Fatalf("path %v: %q is not an object (got %T)", path, key, current)
		}
		current = obj[key]
	}
	value, ok := current.(map[string]any)
	if !ok {
		t.Fatalf("path %v is not an object", path)
	}
	return value
}

// TestOpenAPIViewContract keeps the documented view surface in sync with the
// implementation: the endpoints, the create/patch bodies, the View fields, the
// warnings of a view read and the M1-rejected form/sharing endpoints.
func TestOpenAPIViewContract(t *testing.T) {
	doc := openAPI(t)
	paths := objectAt(t, doc, "paths")
	for _, path := range []string{
		"/tables/{table_id}/views",
		"/views/{view_id}",
		"/views/{view_id}/duplicate",
		"/views/{view_id}/records",
		"/views/{view_id}/form",
		"/views/{view_id}/sharing",
	} {
		if _, ok := paths[path]; !ok {
			t.Fatalf("openapi is missing path %q", path)
		}
	}

	create := objectAt(t, doc, "paths", "/tables/{table_id}/views", "post")
	createSchema := objectAt(t, create, "requestBody", "content", "application/json", "schema")
	for _, member := range []string{"name", "type", "visibility", "config"} {
		if _, ok := objectAt(t, createSchema, "properties")[member]; !ok {
			t.Fatalf("the view create body must document %q", member)
		}
	}
	if _, ok := objectAt(t, create, "responses")["422"]; !ok {
		t.Fatalf("view creation must document 422")
	}

	view := objectAt(t, doc, "components", "schemas", "View")
	for _, member := range []string{"id", "table_id", "name", "type", "visibility", "config", "version", "created_by"} {
		if _, ok := objectAt(t, view, "properties")[member]; !ok {
			t.Fatalf("the View schema must document %q", member)
		}
	}

	records := objectAt(t, doc, "paths", "/views/{view_id}/records", "get")
	recordsSchema := objectAt(t, records, "responses", "200", "content", "application/json", "schema")
	for _, member := range []string{"items", "total", "next_cursor", "warnings"} {
		if _, ok := objectAt(t, recordsSchema, "properties")[member]; !ok {
			t.Fatalf("the view records response must document %q", member)
		}
	}
	warnings := objectAt(t, recordsSchema, "properties", "warnings")
	itemSchema := objectAt(t, warnings, "items")
	for _, member := range []string{"field", "code", "message"} {
		if _, ok := objectAt(t, itemSchema, "properties")[member]; !ok {
			t.Fatalf("a view warning must document %q", member)
		}
	}

	patch := objectAt(t, doc, "paths", "/views/{view_id}", "patch")
	patchBody := objectAt(t, patch, "requestBody", "content", "application/json", "schema")
	for _, member := range []string{"name", "config", "version"} {
		if _, ok := objectAt(t, patchBody, "properties")[member]; !ok {
			t.Fatalf("the view patch body must document %q", member)
		}
	}
	if _, ok := objectAt(t, patch, "responses")["409"]; !ok {
		t.Fatalf("the view patch must document 409")
	}
	if _, ok := objectAt(t, doc, "paths", "/views/{view_id}", "delete", "responses")["409"]; !ok {
		t.Fatalf("view deletion must document 409")
	}
}
