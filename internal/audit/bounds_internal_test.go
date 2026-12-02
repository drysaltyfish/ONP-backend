package audit

import (
	"strings"
	"testing"
)

// TestNewRequiresDatabasePool covers the construction contract of ticket 39:
// every append, query and export of the slice needs the pool, it is
// constructor input with no dependency cycle, and the error names the missing
// seam instead of leaving a request-time 500.
func TestNewRequiresDatabasePool(t *testing.T) {
	if _, err := New(Deps{}); err == nil || !strings.Contains(err.Error(), "database pool") {
		t.Fatalf("audit.New without a pool = %v, want an error naming the database pool", err)
	}
}
