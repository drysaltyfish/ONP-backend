package jobs

import (
	"strings"
	"testing"
)

// TestCanTransitionIsTheWholeStateMachine locks the machine: the legal moves
// are the ones the framework performs, and every other pair is refused. The
// database UPDATEs carry the same expected source status, so this table is the
// contract both the service and the sweep follow.
func TestCanTransitionIsTheWholeStateMachine(t *testing.T) {
	legal := []struct{ from, to Status }{
		{StatusPending, StatusRunning},
		{StatusPending, StatusCancelled},
		{StatusPending, StatusExpired},
		{StatusRunning, StatusSucceeded},
		{StatusRunning, StatusFailed},
		{StatusRunning, StatusCancelled},
		{StatusRunning, StatusExpired},
	}
	for _, c := range legal {
		if !canTransition(c.from, c.to) {
			t.Errorf("%s → %s must be legal", c.from, c.to)
		}
	}
	illegal := []struct{ from, to Status }{
		{StatusPending, StatusSucceeded},
		{StatusPending, StatusFailed},
		{StatusRunning, StatusPending},
		{StatusSucceeded, StatusRunning},
		{StatusSucceeded, StatusFailed},
		{StatusFailed, StatusRunning},
		{StatusFailed, StatusPending},
		{StatusCancelled, StatusRunning},
		{StatusExpired, StatusPending},
	}
	for _, c := range illegal {
		if canTransition(c.from, c.to) {
			t.Errorf("%s → %s must be refused", c.from, c.to)
		}
	}
	for _, status := range []Status{StatusSucceeded, StatusFailed, StatusCancelled, StatusExpired} {
		if !status.Terminal() {
			t.Errorf("%s must be terminal", status)
		}
		if len(transitions[status]) != 0 {
			t.Errorf("%s is terminal but declares outgoing transitions", status)
		}
	}
	for _, status := range []Status{StatusPending, StatusRunning} {
		if status.Terminal() {
			t.Errorf("%s must not be terminal", status)
		}
	}
}

// TestSanitizeFilenameReducesToADisplayName states the filename rule the
// artifact store depends on: no separator, no traversal, no control character,
// never empty, never longer than the limit.
func TestSanitizeFilenameReducesToADisplayName(t *testing.T) {
	for _, c := range []struct{ given, want string }{
		{"", "artifact"},
		{"   ", "artifact"},
		{"..", "artifact"},
		{".hidden.csv", "hidden.csv"},
		{"a/b/c.csv", "c.csv"},
		{"a\\b\\c.csv", "c.csv"},
		{"../../../etc/passwd", "passwd"},
		{"tab\there.csv", "tabhere.csv"},
		{"quote\"and|pipe.csv", "quote_and_pipe.csv"},
		{strings.Repeat("a", 200) + ".csv", strings.Repeat("a", 120)},
	} {
		if got := sanitizeFilename(c.given); got != c.want {
			t.Errorf("sanitizeFilename(%q) = %q, want %q", c.given, got, c.want)
		}
	}
}

// TestKindAndArtifactKindEnumsRejectUnknownValues keeps the two CHECK
// constraints of the migration and the Go enums in step.
func TestKindAndArtifactKindEnumsRejectUnknownValues(t *testing.T) {
	for _, kind := range []Kind{KindImport, KindExport, KindAuditExport, KindTableRestore, KindSearchReindex} {
		if !kind.Valid() {
			t.Errorf("%q must be a valid job type", kind)
		}
	}
	for _, kind := range []Kind{"", "imports", "unknown"} {
		if kind.Valid() {
			t.Errorf("%q must not be a valid job type", kind)
		}
	}
	for _, kind := range []ArtifactKind{ArtifactDryRunReport, ArtifactExport, ArtifactAuditExport} {
		if !kind.Valid() {
			t.Errorf("%q must be a valid artifact kind", kind)
		}
	}
	if ArtifactKind("report").Valid() {
		t.Error("an unknown artifact kind must be refused")
	}
}
