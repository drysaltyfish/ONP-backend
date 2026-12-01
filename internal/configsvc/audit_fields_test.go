package configsvc_test

import (
	"bytes"
	"context"
	"encoding/json"
	"strconv"
	"testing"

	"github.com/bitnp/onp-backend/internal/configsvc"
)

// configAuditSummary loads the newest audit row of one action and decodes its
// before/after summaries. The shape under test is what an operator reads back
// from audit_logs, not an in-process value.
func (h *harness) configAuditSummary(action string) (before, after map[string]any) {
	h.t.Helper()
	var beforeRaw, afterRaw []byte
	if err := h.pool.QueryRow(context.Background(),
		`SELECT before_summary, after_summary FROM audit_logs WHERE action=$1
		 ORDER BY created_at DESC, id DESC LIMIT 1`, action).Scan(&beforeRaw, &afterRaw); err != nil {
		h.t.Fatalf("load %s audit summary: %v", action, err)
	}
	decode := func(name string, raw []byte) map[string]any {
		if raw == nil {
			return nil
		}
		out := map[string]any{}
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if err := dec.Decode(&out); err != nil {
			h.t.Fatalf("decode %s summary: %v", name, err)
		}
		return out
	}
	return decode("before", beforeRaw), decode("after", afterRaw)
}

// changedKeysOf reads the changed_keys member and renders it as strings.
func changedKeysOf(t *testing.T, summary map[string]any) []string {
	t.Helper()
	raw, ok := summary["changed_keys"]
	if !ok {
		t.Fatalf("summary %#v has no changed_keys", summary)
	}
	list, ok := raw.([]any)
	if !ok {
		t.Fatalf("changed_keys = %#v, want a list", raw)
	}
	out := make([]string, 0, len(list))
	for _, item := range list {
		key, ok := item.(string)
		if !ok {
			t.Fatalf("changed_keys item = %#v, want a string", item)
		}
		out = append(out, key)
	}
	return out
}

// detailNumber renders one details member, keeping the digits the database
// stored so that a large integer cannot be compared as a float64.
func detailNumber(t *testing.T, summary map[string]any, key string) string {
	t.Helper()
	raw, ok := summary["details"]
	if !ok {
		t.Fatalf("summary %#v has no details", summary)
	}
	details, ok := raw.(map[string]any)
	if !ok {
		t.Fatalf("details = %#v, want a map", raw)
	}
	value, ok := details[key]
	if !ok {
		t.Fatalf("details has no %q: %#v", key, details)
	}
	if value == nil {
		return "null"
	}
	return value.(json.Number).String()
}

func wantChangedKeys(t *testing.T, summary map[string]any, want ...string) {
	t.Helper()
	got := changedKeysOf(t, summary)
	if len(got) != len(want) {
		t.Fatalf("changed_keys = %#v, want %#v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("changed_keys = %#v, want %#v", got, want)
		}
	}
}

// F-PLT-002 requires the before and after value of every configuration change
// in the audit log. The summaries are metadata shaped: the scope facts plus a
// details map holding the concrete key/value pairs.
func TestConfigWriteAuditRecordsChangedValues(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	if _, err := h.svc.SetGlobal(ctx, platformActor(), items(t, map[string]any{configsvc.KeyBatchSize: 500})); err != nil {
		t.Fatalf("first write: %v", err)
	}
	before, after := h.configAuditSummary(configsvc.ActionConfigWrite)
	if before == nil || after == nil {
		t.Fatalf("config.write before/after = %#v/%#v, want summaries", before, after)
	}
	// A first write has no previous stored value, so the old side is null and
	// the new side carries the value that was written.
	if got := detailNumber(t, before, configsvc.KeyBatchSize); got != "null" {
		t.Fatalf("before %s = %s, want null", configsvc.KeyBatchSize, got)
	}
	if got := detailNumber(t, after, configsvc.KeyBatchSize); got != "500" {
		t.Fatalf("after %s = %s, want 500", configsvc.KeyBatchSize, got)
	}
	wantChangedKeys(t, after, configsvc.KeyBatchSize)

	if _, err := h.svc.SetGlobal(ctx, platformActor(), items(t, map[string]any{configsvc.KeyBatchSize: 300})); err != nil {
		t.Fatalf("second write: %v", err)
	}
	before, after = h.configAuditSummary(configsvc.ActionConfigWrite)
	// The second row must show the pair that actually moved: 500 -> 300.
	if got := detailNumber(t, before, configsvc.KeyBatchSize); got != "500" {
		t.Fatalf("before %s = %s, want 500", configsvc.KeyBatchSize, got)
	}
	if got := detailNumber(t, after, configsvc.KeyBatchSize); got != "300" {
		t.Fatalf("after %s = %s, want 300", configsvc.KeyBatchSize, got)
	}
	if got := after["scope"]; got != configsvc.ScopeGlobal {
		t.Fatalf("after scope = %#v, want %q", got, configsvc.ScopeGlobal)
	}
	wantChangedKeys(t, after, configsvc.KeyBatchSize)
	// The version on the row is the version this write created, not the one it
	// replaced: audit and history must point at the same fact.
	if got, want := after["version"], h.maxVersion(configsvc.ScopeGlobal, ""); got != json.Number(strconv.FormatInt(want, 10)) {
		t.Fatalf("after version = %#v, want %d", got, want)
	}
}

// The tenant scope names itself in scope_id so that a reader can tell two
// tenants' configuration audits apart without joining config_versions.
func TestConfigTenantWriteAuditNamesItsScope(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	if _, err := h.svc.SetTenant(ctx, tenantAdminActor(h.tenant), h.tenant, items(t, map[string]any{configsvc.KeyPageSize: 100})); err != nil {
		t.Fatalf("tenant write: %v", err)
	}
	_, after := h.configAuditSummary(configsvc.ActionConfigWrite)
	if got := after["scope"]; got != configsvc.ScopeTenant {
		t.Fatalf("scope = %#v, want %q", got, configsvc.ScopeTenant)
	}
	if got := after["scope_id"]; got != h.tenant {
		t.Fatalf("scope_id = %#v, want %q", got, h.tenant)
	}
	if got := detailNumber(t, after, configsvc.KeyPageSize); got != "100" {
		t.Fatalf("after %s = %s, want 100", configsvc.KeyPageSize, got)
	}
}

// A rollback is a write of an old snapshot, so its audit row must carry the
// values the rollback replaced and the values it restored.
func TestConfigRollbackAuditRecordsBeforeAndAfter(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	platform := platformActor()

	if _, err := h.svc.SetGlobal(ctx, platform, items(t, map[string]any{configsvc.KeyAppCount: 150})); err != nil {
		t.Fatalf("write v1: %v", err)
	}
	v1 := h.maxVersion(configsvc.ScopeGlobal, "")
	if _, err := h.svc.SetGlobal(ctx, platform, items(t, map[string]any{configsvc.KeyAppCount: 120})); err != nil {
		t.Fatalf("write v2: %v", err)
	}
	if _, err := h.svc.SetGlobal(ctx, platform, items(t, map[string]any{configsvc.KeyAppCount: 90})); err != nil {
		t.Fatalf("write v3: %v", err)
	}
	if _, _, err := h.svc.Rollback(ctx, platform, configsvc.ScopeGlobal, "", v1); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if got := h.auditCount(configsvc.ActionConfigRollback); got != 1 {
		t.Fatalf("rollback audits = %d, want 1", got)
	}
	before, after := h.configAuditSummary(configsvc.ActionConfigRollback)
	// v1 restored 150 over the value the previous version left (90).
	if got := detailNumber(t, before, configsvc.KeyAppCount); got != "90" {
		t.Fatalf("rollback before %s = %s, want 90", configsvc.KeyAppCount, got)
	}
	if got := detailNumber(t, after, configsvc.KeyAppCount); got != "150" {
		t.Fatalf("rollback after %s = %s, want 150", configsvc.KeyAppCount, got)
	}
	wantChangedKeys(t, after, configsvc.KeyAppCount)
}
