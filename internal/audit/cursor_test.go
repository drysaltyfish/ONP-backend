package audit_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/bitnp/onp-backend/internal/audit"
	"github.com/bitnp/onp-backend/internal/platform/pagination"
	"github.com/bitnp/onp-backend/internal/platform/ports"
)

// auditCursorSecret is the fixed signing key of the audit cursor tests.
var auditCursorSecret = []byte("0123456789abcdef0123456789abcdef")

// seedAuditRows writes n plain audit rows of tenant-a.
func seedAuditRows(h *apiHarness, n int) {
	events := make([]ports.AuditEvent, 0, n)
	for i := 0; i < n; i++ {
		events = append(events, ports.AuditEvent{
			TenantID: "tenant-a", Action: "group.create", ResourceType: "group",
			ResourceID: "g" + string(rune('a'+i)),
		})
	}
	h.seed(events...)
}

// TestAuditCursorIsSigned pins the audit cursor to the platform key: a client
// must not be able to rewrite its place in the log, which the old unsigned
// base64 cursor allowed.
func TestAuditCursorIsSigned(t *testing.T) {
	h := newAPIHarness(t, func(d *audit.Deps) { d.CursorSecret = auditCursorSecret })
	seedAuditRows(h, 3)

	res := h.do(http.MethodGet, "/v1/admin/audit?limit=2", "tenant-a")
	if res.status != http.StatusOK {
		t.Fatalf("first page = %d %s", res.status, res.body)
	}
	cursor, _ := res.json(t)["next_cursor"].(string)
	if cursor == "" {
		t.Fatalf("first page carries no next_cursor: %s", res.body)
	}
	payload := auditCursorPayload(t, cursor)

	// A rewritten position with no signature must be refused.
	var position map[string]any
	if err := json.Unmarshal(payload, &position); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	position["id"] = "forged-id"
	forged, err := json.Marshal(position)
	if err != nil {
		t.Fatalf("encode forged payload: %v", err)
	}
	assertAuditCursorRejected(t, h, signedCursor(forged, nil))

	// One flipped byte of a body the platform key really signed is refused as
	// well: the signature matches, the body no longer decodes.
	flipped := append([]byte(nil), payload...)
	flipped[len(flipped)/2] ^= 0x01
	assertAuditCursorRejected(t, h, signedCursor(flipped, auditCursorSecret))

	// A body signed with another key is not the platform key either.
	foreign, err := pagination.NewCodec([]byte("ffffffffffffffffffffffffffffffff")).Encode(json.RawMessage(payload))
	if err != nil {
		t.Fatalf("encode foreign cursor: %v", err)
	}
	assertAuditCursorRejected(t, h, foreign)

	// A token the platform key really signed is accepted: the audit list reads
	// its cursors through the shared codec.
	genuine, err := pagination.NewCodec(auditCursorSecret).Encode(json.RawMessage(payload))
	if err != nil {
		t.Fatalf("encode genuine cursor: %v", err)
	}
	accepted := h.do(http.MethodGet, "/v1/admin/audit?limit=2&cursor="+url.QueryEscape(genuine), "tenant-a")
	if accepted.status != http.StatusOK {
		t.Fatalf("signed cursor = %d %s", accepted.status, accepted.body)
	}
}

// TestAuditCursorPageMatchesOffsetMode checks that the signed cursor walks the
// log exactly like offset paging does.
func TestAuditCursorPageMatchesOffsetMode(t *testing.T) {
	h := newAPIHarness(t, func(d *audit.Deps) { d.CursorSecret = auditCursorSecret })
	seedAuditRows(h, 5)

	byOffset := h.do(http.MethodGet, "/v1/admin/audit?limit=2&offset=2", "tenant-a")
	if byOffset.status != http.StatusOK {
		t.Fatalf("offset page = %d %s", byOffset.status, byOffset.body)
	}
	first := h.do(http.MethodGet, "/v1/admin/audit?limit=2", "tenant-a")
	cursor, _ := first.json(t)["next_cursor"].(string)
	if cursor == "" {
		t.Fatalf("first page carries no next_cursor: %s", first.body)
	}
	byCursor := h.do(http.MethodGet, "/v1/admin/audit?limit=2&cursor="+url.QueryEscape(cursor), "tenant-a")
	if byCursor.status != http.StatusOK {
		t.Fatalf("cursor page = %d %s", byCursor.status, byCursor.body)
	}
	if got, want := auditEntryIDs(t, byCursor), auditEntryIDs(t, byOffset); !equalEntryIDs(got, want) {
		t.Fatalf("cursor page = %v, offset page = %v", got, want)
	}
	if _, present := byCursor.json(t)["total"]; present {
		t.Fatalf("cursor mode must not report a total: %s", byCursor.body)
	}
}

// TestAuditCursorRejectsBothForms keeps the mutual exclusion of offset and
// cursor a validation failure, not an unsupported pagination form.
func TestAuditCursorRejectsBothForms(t *testing.T) {
	h := newAPIHarness(t, func(d *audit.Deps) { d.CursorSecret = auditCursorSecret })
	seedAuditRows(h, 2)
	res := h.do(http.MethodGet, "/v1/admin/audit?offset=0&cursor=abc", "tenant-a")
	if res.status != http.StatusUnprocessableEntity || res.code(t) != "validation.invalid" {
		t.Fatalf("offset+cursor = %d %q %s", res.status, res.code(t), res.body)
	}
}

// auditCursorPayload returns the signed body of a token.
func auditCursorPayload(t *testing.T, cursor string) []byte {
	t.Helper()
	parts := strings.Split(cursor, ".")
	if len(parts) != 3 {
		t.Fatalf("cursor %q does not carry three parts", cursor)
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatalf("decode cursor payload: %v", err)
	}
	return payload
}

// assertAuditCursorRejected sends a token as the cursor of an audit list read
// and expects the 422 of a client mistake.
func assertAuditCursorRejected(t *testing.T, h *apiHarness, token string) {
	t.Helper()
	res := h.do(http.MethodGet, "/v1/admin/audit?limit=2&cursor="+url.QueryEscape(token), "tenant-a")
	if res.status != http.StatusUnprocessableEntity || res.code(t) != "validation.invalid" {
		t.Fatalf("forged cursor = %d %q %s, want 422 validation.invalid", res.status, res.code(t), res.body)
	}
}

// signedCursor renders a token of raw payload bytes with key, mirroring the
// codec wire format. The shared Encode only signs encodable values, and this
// test needs a signed body that is not valid JSON to prove the audit list
// rejects it instead of trusting the signature alone.
func signedCursor(payload, key []byte) string {
	signed := pagination.CursorVersion + "." + base64.RawURLEncoding.EncodeToString(payload)
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(signed))
	return signed + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func auditEntryIDs(t *testing.T, res apiResult) []string {
	t.Helper()
	items, _ := res.json(t)["items"].([]any)
	ids := make([]string, 0, len(items))
	for _, item := range items {
		entry, _ := item.(map[string]any)
		id, _ := entry["id"].(string)
		ids = append(ids, id)
	}
	return ids
}

func equalEntryIDs(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range want {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

// TestAuditCursorIsBoundToItsList keeps a cursor inside the list that issued
// it: a position minted by the alert stream must not page the audit log, or a
// tenant administrator could walk rows the alert filters never selected.
func TestAuditCursorIsBoundToItsList(t *testing.T) {
	h := newAPIHarness(t)
	seedAuditRows(h, 3)
	ctx := context.Background()
	h.svc.Emit(ctx, ports.AlertEvent{TenantID: "tenant-a", Level: "error", Source: audit.SourceDBWrite, Summary: "first"})
	h.svc.Emit(ctx, ports.AlertEvent{TenantID: "tenant-a", Level: "error", Source: audit.SourceDBWrite, Summary: "second"})
	h.svc.FlushAlerts(ctx)

	alerts := h.do(http.MethodGet, "/v1/admin/alerts?limit=1", "tenant-a")
	if alerts.status != http.StatusOK {
		t.Fatalf("alerts first page = %d %s", alerts.status, alerts.body)
	}
	cursor, _ := alerts.json(t)["next_cursor"].(string)
	if cursor == "" {
		t.Fatalf("alerts first page carries no next_cursor: %s", alerts.body)
	}

	res := h.do(http.MethodGet, "/v1/admin/audit?limit=1&cursor="+url.QueryEscape(cursor), "tenant-a")
	if res.status != http.StatusUnprocessableEntity || res.code(t) != "validation.invalid" {
		t.Fatalf("alert cursor on the audit list = %d %q %s, want 422 validation.invalid", res.status, res.code(t), res.body)
	}
	assertAuditCursorField(t, res)
}

// TestAuditCursorIsBoundToItsFilter keeps a cursor on the filter that minted
// it: continuing a page with another action must not silently skip or repeat
// rows outside that action.
func TestAuditCursorIsBoundToItsFilter(t *testing.T) {
	h := newAPIHarness(t)
	h.seed(
		ports.AuditEvent{TenantID: "tenant-a", Action: "group.create", ResourceType: "group", ResourceID: "g1"},
		ports.AuditEvent{TenantID: "tenant-a", Action: "group.create", ResourceType: "group", ResourceID: "g2"},
		ports.AuditEvent{TenantID: "tenant-a", Action: "user.update", ResourceType: "user", ResourceID: "u1"},
	)

	first := h.do(http.MethodGet, "/v1/admin/audit?limit=1&action=group.create", "tenant-a")
	if first.status != http.StatusOK {
		t.Fatalf("first page = %d %s", first.status, first.body)
	}
	cursor, _ := first.json(t)["next_cursor"].(string)
	if cursor == "" {
		t.Fatalf("first page carries no next_cursor: %s", first.body)
	}

	res := h.do(http.MethodGet, "/v1/admin/audit?limit=1&action=user.update&cursor="+url.QueryEscape(cursor), "tenant-a")
	if res.status != http.StatusUnprocessableEntity || res.code(t) != "validation.invalid" {
		t.Fatalf("reused cursor with another action = %d %q %s, want 422 validation.invalid", res.status, res.code(t), res.body)
	}
	assertAuditCursorField(t, res)

	// The same token with the filter that minted it still pages.
	accepted := h.do(http.MethodGet, "/v1/admin/audit?limit=1&action=group.create&cursor="+url.QueryEscape(cursor), "tenant-a")
	if accepted.status != http.StatusOK {
		t.Fatalf("cursor with its own filter = %d %s", accepted.status, accepted.body)
	}
}

// assertAuditCursorField checks the rejection points at the cursor parameter
// in the historical details shape.
func assertAuditCursorField(t *testing.T, res apiResult) {
	t.Helper()
	envelope, _ := res.json(t)["error"].(map[string]any)
	details, _ := envelope["details"].(map[string]any)
	fields, _ := details["fields"].([]any)
	if len(fields) == 0 {
		t.Fatalf("cursor error carries no fields: %s", res.body)
	}
	first, _ := fields[0].(map[string]any)
	if first["field"] != "cursor" {
		t.Fatalf("cursor error field = %v, want cursor: %s", first["field"], res.body)
	}
}
