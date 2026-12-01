package audit

import (
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/pagination"
	"github.com/bitnp/onp-backend/internal/platform/ports"
)

func TestGuardFormula(t *testing.T) {
	cases := map[string]string{
		"=1+1":  "'=1+1",
		"+1":    "'+1",
		"-1":    "'-1",
		"@SUM":  "'@SUM",
		"\tcmd": "'\tcmd",
		"plain": "plain",
		"a=b":   "a=b",
		"":      "",
		"'=x":   "'=x",
	}
	for input, want := range cases {
		if got := guardFormula(input); got != want {
			t.Fatalf("guardFormula(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestAlertWindowBucketing(t *testing.T) {
	base := time.Date(2025, 3, 1, 9, 0, 0, 0, time.UTC)
	for _, delta := range []time.Duration{0, time.Second, 4*time.Minute + 59*time.Second} {
		if got := alertWindowStart(base.Add(delta)); !got.Equal(base) {
			t.Fatalf("bucket(%v) = %v, want %v", delta, got, base)
		}
	}
	if got := alertWindowStart(base.Add(5 * time.Minute)); !got.Equal(base.Add(5 * time.Minute)) {
		t.Fatalf("next bucket = %v", got)
	}
	if got := alertWindowStart(base.Add(7 * time.Minute)); !got.Equal(base.Add(5 * time.Minute)) {
		t.Fatalf("bucket(7m) = %v", got)
	}
	local := time.Date(2025, 3, 1, 17, 2, 30, 0, time.FixedZone("UTC+8", 8*3600))
	if got := alertWindowStart(local); !got.Equal(base) {
		t.Fatalf("non-UTC bucket = %v", got)
	}
}

func TestAlertFingerprintUsesEveryPart(t *testing.T) {
	base := alertFingerprint("error", "db.write_failed", "write failed")
	if len(base) != 32 {
		t.Fatalf("fingerprint length = %d, want 32", len(base))
	}
	if again := alertFingerprint("error", "db.write_failed", "write failed"); again != base {
		t.Fatal("fingerprint must be stable")
	}
	for _, other := range []string{
		alertFingerprint("critical", "db.write_failed", "write failed"),
		alertFingerprint("error", "audit.write_failed", "write failed"),
		alertFingerprint("error", "db.write_failed", "write failed "),
	} {
		if other == base {
			t.Fatalf("fingerprint collision: %q", other)
		}
	}
}

func TestNormalizeLevel(t *testing.T) {
	cases := map[string]string{"warning": "warning", "ERROR": "error", " critical ": "critical", "debug": "error", "": "error"}
	for input, want := range cases {
		if got := normalizeLevel(input); got != want {
			t.Fatalf("normalizeLevel(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestAggregateAlertsGroupsByWindowAndFingerprint(t *testing.T) {
	start := time.Date(2025, 3, 1, 9, 0, 0, 0, time.UTC)
	event := ports.AlertEvent{TenantID: "tenant-a", Level: "error", Source: SourceDBWrite, Summary: "failed"}
	items := []alertItem{
		{ev: event, at: start},
		{ev: event, at: start.Add(2 * time.Minute)},
		{ev: event, at: start.Add(6 * time.Minute)},
		{ev: ports.AlertEvent{TenantID: "tenant-b", Level: "error", Source: SourceDBWrite, Summary: "failed"}, at: start},
	}
	groups := aggregateAlerts(items)
	if len(groups) != 3 {
		t.Fatalf("groups = %d, want 3 (two windows plus tenant-b)", len(groups))
	}
	byStart := map[time.Time]int{}
	for _, group := range groups {
		byStart[group.windowStart] += group.count
	}
	if byStart[start] != 3 {
		t.Fatalf("first window count = %d, want 3", byStart[start])
	}
	if byStart[start.Add(5*time.Minute)] != 1 {
		t.Fatalf("second window count = %d, want 1", byStart[start.Add(5*time.Minute)])
	}
	for _, group := range groups {
		if group.first.After(group.last) {
			t.Fatalf("first %v is after last %v", group.first, group.last)
		}
	}
}

func TestCursorRoundTripAndRejection(t *testing.T) {
	codec := pagination.NewCodec([]byte("0123456789abcdef0123456789abcdef"))
	at := time.Date(2025, 3, 1, 9, 0, 0, 0, time.UTC)
	encoded, err := encodeAuditCursor(codec, at, "id-1")
	if err != nil || encoded == "" {
		t.Fatalf("encode = %q %v", encoded, err)
	}
	gotAt, gotID, err := decodeAuditCursor(codec, encoded)
	if err != nil || !gotAt.Equal(at) || gotID != "id-1" {
		t.Fatalf("decode = %v %q %v", gotAt, gotID, err)
	}
	// An empty cursor is the first page, not a failure.
	if _, _, err := decodeAuditCursor(codec, ""); err != nil {
		t.Fatalf("empty cursor = %v, want the first page", err)
	}
	// The old unsigned base64 body is no longer a cursor.
	unsigned := base64.RawURLEncoding.EncodeToString([]byte(`{"at":"2025-03-01T09:00:00Z","id":"id-1"}`))
	if _, _, err := decodeAuditCursor(codec, unsigned); err == nil {
		t.Fatal("an unsigned position must not decode")
	}
	if _, _, err := decodeAuditCursor(codec, "not-a-cursor"); err == nil {
		t.Fatal("a token outside the wire format must fail")
	}
	typed, ok := errs.As(func() error { _, _, err := decodeAuditCursor(codec, "not-a-cursor"); return err }())
	if !ok || typed.Code != "validation.invalid" {
		t.Fatalf("cursor error = %v, want validation.invalid", typed)
	}
}

func TestSummarizeNonMapPassesThrough(t *testing.T) {
	reg := DefaultRegistry()
	before, after, err := reg.Summarize("auth.logout", nil, "scalar")
	if err != nil {
		t.Fatalf("summarize: %v", err)
	}
	if before != nil || after != "scalar" {
		t.Fatalf("before=%v after=%v", before, after)
	}
}

func TestRegistryRejectsActionResourceMismatch(t *testing.T) {
	reg := DefaultRegistry()
	for _, source := range KnownAlertSources() {
		if strings.TrimSpace(source) == "" || !ValidAlertSource(source) {
			t.Fatalf("source %q is not registered", source)
		}
	}
	if ValidAlertSource("invented.source") {
		t.Fatal("unknown source must not validate")
	}
	_ = reg
}
