package io_test

import (
	"os"
	"strings"
	"testing"
)

// TestIoDoesNotCarryTheTaskProjection is the structural half of ticket 26 item
// 3: the jobs table and its artifact table have exactly one owner
// (internal/platform/jobs). The import and export lists project that owner's
// rows, so a column added to the task table reaches both endpoints without an
// io change; any SQL here would be the second projection that silently loses
// fields.
func TestIoDoesNotCarryTheTaskProjection(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read package directory: %v", err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		source, err := os.ReadFile(name)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		for _, forbidden := range []string{"FROM jobs", "FROM job_artifacts", "job_artifacts WHERE"} {
			if strings.Contains(string(source), forbidden) {
				t.Fatalf("%s contains %q: the task projection belongs to internal/platform/jobs", name, forbidden)
			}
		}
	}
}
