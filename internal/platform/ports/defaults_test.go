package ports_test

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestNoHandRolledAlertDefault fails when a constructor copies the
// "nil sink becomes LogAlert" branch instead of calling ports.AlertOr. The
// helper exists because four slices wrote the same three lines; a fifth copy
// is the signal that the default is being re-invented instead of shared.
func TestNoHandRolledAlertDefault(t *testing.T) {
	root := filepath.Join("..", "..", "..", "internal")
	ownPackage := filepath.Join(root, "platform", "ports")
	var offenders []string
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		if filepath.Dir(path) == ownPackage {
			return nil
		}
		body, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		if bytes.Contains(body, []byte("LogAlert{")) {
			offenders = append(offenders, path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk internal/: %v", err)
	}
	if len(offenders) > 0 {
		t.Fatalf("hand-rolled alert default in %d file(s); use ports.AlertOr instead: %s",
			len(offenders), strings.Join(offenders, ", "))
	}
}
