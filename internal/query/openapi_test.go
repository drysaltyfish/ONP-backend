package query_test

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

func at(t *testing.T, root any, path ...string) any {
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

func objectAt(t *testing.T, root any, path ...string) map[string]any {
	t.Helper()
	value, ok := at(t, root, path...).(map[string]any)
	if !ok {
		t.Fatalf("path %v is not an object", path)
	}
	return value
}

// TestOpenAPIRecordReadContract keeps the documented read endpoints, their
// pagination envelope and the DSL shape in sync with the implementation.
func TestOpenAPIRecordReadContract(t *testing.T) {
	doc := openAPI(t)
	paths := objectAt(t, doc, "paths")
	for _, path := range []string{
		"/tables/{table_id}/records",
		"/tables/{table_id}/records:query",
		"/tables/{table_id}/records/{record_id}",
	} {
		if _, ok := paths[path]; !ok {
			t.Fatalf("openapi is missing path %q", path)
		}
	}
	list := objectAt(t, doc, "paths", "/tables/{table_id}/records", "get")
	listSchema := objectAt(t, list, "responses", "200", "content", "application/json", "schema")
	for _, member := range []string{"items", "total", "next_cursor"} {
		if _, ok := objectAt(t, listSchema, "properties")[member]; !ok {
			t.Fatalf("the list response must document %q", member)
		}
	}
	query := objectAt(t, doc, "paths", "/tables/{table_id}/records:query", "post")
	querySchema := objectAt(t, query, "requestBody", "content", "application/json", "schema")
	if ref, _ := querySchema["$ref"].(string); ref != "#/components/schemas/RecordQuery" {
		t.Fatalf("the query body must be RecordQuery, got %v", querySchema)
	}
	recordQuery := objectAt(t, doc, "components", "schemas", "RecordQuery")
	for _, member := range []string{"filter", "sort", "offset", "cursor", "limit", "fields"} {
		if _, ok := objectAt(t, recordQuery, "properties")[member]; !ok {
			t.Fatalf("RecordQuery must document %q", member)
		}
	}
	sortKey := objectAt(t, recordQuery, "properties", "sort")
	if limit, _ := sortKey["maxItems"].(int); limit != 3 {
		t.Fatalf("sort must cap at 3 keys, got %v", sortKey["maxItems"])
	}
	// The top level of the DSL allows or/not as well; requiring `and` would
	// describe a language the compiler rejects queries against.
	filterGroup := objectAt(t, doc, "components", "schemas", "FilterGroup")
	if required, ok := filterGroup["required"].([]any); ok {
		for _, item := range required {
			if item == "and" {
				t.Fatalf("FilterGroup must not require `and`: %v", required)
			}
		}
	}
	// The single read documents the explicit field selection.
	single := objectAt(t, doc, "paths", "/tables/{table_id}/records/{record_id}", "get")
	params, _ := single["parameters"].([]any)
	found := false
	for _, param := range params {
		if object, ok := param.(map[string]any); ok && object["name"] == "fields" {
			found = true
		}
	}
	if !found {
		t.Fatalf("the single read must document the fields parameter")
	}
}
