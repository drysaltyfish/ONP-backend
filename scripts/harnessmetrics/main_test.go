package main

import (
	"os"
	"path/filepath"
	"testing"
)

// sharedType and sharedFunc are spelled once so the expected size below comes
// from the source text, not from the measurement it is supposed to check.
const sharedType = `type sharedFixture struct {
	name string
}`

const sharedFunc = `func sharedHelper(t *testing.T) {
	t.Helper()
	_ = sharedFixture{}
}`

const sharedDecl = sharedType + "\n\n" + sharedFunc

func writeFixture(t *testing.T, root, rel, body string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", rel, err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write %s: %v", rel, err)
	}
}

// A declaration is harness surface only when two test files of the same
// package mention it. One file using its own helper is a local detail; a file
// that never mentions its own helper is dead code.
func TestMeasureCountsDeclarationsReferencedByTwoTestFiles(t *testing.T) {
	root := t.TempDir()
	writeFixture(t, root, "pkg/fixtures_test.go", "package pkg\n\nimport \"testing\"\n\n"+sharedDecl+"\n")
	writeFixture(t, root, "pkg/a_test.go", `package pkg

import "testing"

func TestA(t *testing.T) { sharedHelper(t); _ = sharedFixture{} }
`)
	writeFixture(t, root, "pkg/b_test.go", `package pkg

import "testing"

func TestB(t *testing.T) { sharedHelper(t); _ = sharedFixture{} }
`)
	writeFixture(t, root, "pkg/c_test.go", `package pkg

func localOnly() {}

func TestC(t *testing.T) { localOnly() }
`)

	report, err := measure(root)
	if err != nil {
		t.Fatalf("measure: %v", err)
	}
	if want := len(sharedType) + len(sharedFunc); report.support != want {
		t.Fatalf("support = %d, want %d (only the two shared declarations)", report.support, want)
	}
}

// Renaming the file that holds the shared declarations must not move the
// number: the old metric keyed on the basename containing "harness", so a
// rename made the ratchet silently pass.
func TestMeasureDoesNotDependOnTheFileName(t *testing.T) {
	write := func(t *testing.T, name string) int {
		t.Helper()
		root := t.TempDir()
		writeFixture(t, root, "pkg/"+name, "package pkg\n\nimport \"testing\"\n\n"+sharedDecl+"\n")
		writeFixture(t, root, "pkg/a_test.go", `package pkg

import "testing"

func TestA(t *testing.T) { sharedHelper(t) }
`)
		writeFixture(t, root, "pkg/b_test.go", `package pkg

import "testing"

func TestB(t *testing.T) { sharedHelper(t) }
`)
		report, err := measure(root)
		if err != nil {
			t.Fatalf("measure: %v", err)
		}
		return report.support
	}

	harnessNamed := write(t, "harness_test.go")
	renamed := write(t, "fixtures_test.go")
	if harnessNamed != renamed {
		t.Fatalf("support depends on the file name: harness_test.go = %d, fixtures_test.go = %d", harnessNamed, renamed)
	}
	if renamed == 0 {
		t.Fatal("a shared declaration must count as support")
	}
}

// A declaration that only its own file mentions is local; a declaration the
// file never mentions is dead. Neither is harness surface.
func TestMeasureIgnoresLocalAndUnusedDeclarations(t *testing.T) {
	root := t.TempDir()
	writeFixture(t, root, "pkg/fixtures_test.go", `package pkg

type unusedFixture struct{}

type localFixture struct{}

func useLocal() { _ = localFixture{} }

func TestLocal(t *testing.T) { useLocal() }
`)

	report, err := measure(root)
	if err != nil {
		t.Fatalf("measure: %v", err)
	}
	if report.support != 0 {
		t.Fatalf("support = %d, want 0 (local and unused declarations are not shared)", report.support)
	}
}

// The seam annotation keeps working on the reference-based metric: a bare
// constructor without "// seam:" is a duplicated assembly pattern.
func TestMeasureFlagsUnannotatedConstruction(t *testing.T) {
	body := func(annotation string) string {
		return "package pkg\n\nimport \"github.com/bitnp/onp-backend/internal/audit\"\n\n" + annotation +
			"func build() *audit.Service { return audit.New(audit.Deps{}) }\n"
	}
	root := t.TempDir()
	writeFixture(t, root, "pkg/bare_test.go", body(""))
	report, err := measure(root)
	if err != nil {
		t.Fatalf("measure: %v", err)
	}
	if len(report.duplicates) != 1 {
		t.Fatalf("duplicates = %d, want 1 for an unannotated constructor", len(report.duplicates))
	}

	annotated := t.TempDir()
	writeFixture(t, annotated, "pkg/seam_test.go", body("// seam: fixture needs a frozen clock\n"))
	report, err = measure(annotated)
	if err != nil {
		t.Fatalf("measure annotated: %v", err)
	}
	if len(report.duplicates) != 0 {
		t.Fatalf("duplicates = %d, want 0 with a seam annotation", len(report.duplicates))
	}
}
