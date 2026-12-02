package link_test

import (
	"net/http"
	"reflect"
	"testing"

	"github.com/bitnp/onp-backend/internal/records"
)

// warningsOf reads the warnings member of a dry-run answer. The member is part
// of the contract (it is always present), so a missing or non-array value is a
// failure of the shape, not an empty list.
func (h *harness) warningsOf(res apiResponse) []map[string]any {
	h.t.Helper()
	raw, present := res.body["warnings"]
	if !present {
		h.t.Fatalf("the dry run answer has no warnings member: %s", res.raw)
	}
	items, ok := raw.([]any)
	if !ok {
		h.t.Fatalf("warnings = %T, want an array: %s", raw, res.raw)
	}
	out := make([]map[string]any, 0, len(items))
	for _, item := range items {
		entry, ok := item.(map[string]any)
		if !ok {
			h.t.Fatalf("warning = %T, want an object: %s", item, res.raw)
		}
		out = append(out, entry)
	}
	return out
}

// TestDryRunOnARelationTableReportsTheDerivedValueGap covers the dry run of a
// record with relation cells: it accepts the record, writes nothing (no
// record, no edge, no operation) and says in warnings[] that the derived
// relation value is not previewed. Before the warning existed this answer was
// either a 500 (the preview reaching the edge maintenance) or a silent "valid"
// that read like a complete check.
func TestDryRunOnARelationTableReportsTheDerivedValueGap(t *testing.T) {
	h, f := newDuplexFixture(t)

	res := h.post("/v1/tables/"+f.sourceTable+"/records:validate", map[string]any{
		"data": map[string]any{f.duplexField: []any{f.targetA, f.targetB}},
	}, f.tenant, f.admin)
	if res.status != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", res.status, res.raw)
	}
	if valid, _ := res.body["valid"].(bool); !valid {
		t.Fatalf("valid = %v, want true: %s", res.body["valid"], res.raw)
	}
	if errors, _ := res.body["errors"].([]any); len(errors) != 0 {
		t.Fatalf("errors = %v, want none: %s", errors, res.raw)
	}
	warnings := h.warningsOf(res)
	if len(warnings) != 1 {
		t.Fatalf("warnings = %v, want the one relation warning", warnings)
	}
	if got := warnings[0]["code"]; got != records.WarningRelationValuesNotPreviewed {
		t.Fatalf("warning code = %v, want %q", got, records.WarningRelationValuesNotPreviewed)
	}
	if message, _ := warnings[0]["message"].(string); message == "" {
		t.Fatalf("warning has no message: %v", warnings[0])
	}

	// The same warning covers the M1 single-target link type.
	h2, f2 := newLinkFixture(t)
	linkRes := h2.post("/v1/tables/"+f2.sourceTable+"/records:validate", map[string]any{
		"data": map[string]any{f2.linkField: f2.targetRecord},
	}, f2.tenant, f2.admin)
	if linkRes.status != http.StatusOK {
		t.Fatalf("link dry run status = %d: %s", linkRes.status, linkRes.raw)
	}
	if valid, _ := linkRes.body["valid"].(bool); !valid {
		t.Fatalf("link dry run valid = %v: %s", linkRes.body["valid"], linkRes.raw)
	}
	if got := h2.warningsOf(linkRes); len(got) != 1 || got[0]["code"] != records.WarningRelationValuesNotPreviewed {
		t.Fatalf("link dry run warnings = %v", got)
	}

	// A rejected value keeps the warning: the gap is a coverage note of the
	// dry run, not a property of the verdict.
	invalidRes := h.post("/v1/tables/"+f.sourceTable+"/records:validate", map[string]any{
		"data": map[string]any{f.duplexField: []any{testIDs.New()}},
	}, f.tenant, f.admin)
	if invalidRes.status != http.StatusOK {
		t.Fatalf("invalid dry run status = %d: %s", invalidRes.status, invalidRes.raw)
	}
	if valid, _ := invalidRes.body["valid"].(bool); valid {
		t.Fatalf("a missing target must not validate: %s", invalidRes.raw)
	}
	if got := h.warningsOf(invalidRes); len(got) != 1 || got[0]["code"] != records.WarningRelationValuesNotPreviewed {
		t.Fatalf("invalid dry run warnings = %v", got)
	}

	// Nothing of the dry run landed: no record, no relation edge, no operation.
	if got := h.countRows("SELECT count(*) FROM records WHERE table_id=$1", f.sourceTable); got != 0 {
		t.Fatalf("the dry run wrote %d records", got)
	}
	if got := h.relationEdges(f.sourceTable); got != 0 {
		t.Fatalf("the dry run wrote %d relation edges", got)
	}
	if got := h.relationEdges(f.targetTable); got != 0 {
		t.Fatalf("the dry run wrote %d mirror edges", got)
	}
	if got := h.countRows("SELECT count(*) FROM operations WHERE table_id=$1", f.sourceTable); got != 0 {
		t.Fatalf("the dry run wrote %d operations", got)
	}
}

// TestRealWriteStillDerivesTheRelationEdges is the other half of the gap the
// dry run reports: the very record the dry run accepted derives its edges and
// its snapshot when it is really written, and the other side of the relation is
// refreshed in the same transaction.
func TestRealWriteStillDerivesTheRelationEdges(t *testing.T) {
	h, f := newDuplexFixture(t)
	forward := h.fieldNamed(f.tenant, f.admin, f.sourceTable, "related")
	mirror := h.fieldNamed(f.tenant, f.admin, f.targetTable, "orders")

	payload := []any{f.targetB, f.targetA, f.targetB}
	res := h.post("/v1/tables/"+f.sourceTable+"/records:validate", map[string]any{
		"data": map[string]any{f.duplexField: payload},
	}, f.tenant, f.admin)
	if res.status != http.StatusOK {
		t.Fatalf("dry run status = %d: %s", res.status, res.raw)
	}
	if valid, _ := res.body["valid"].(bool); !valid {
		t.Fatalf("dry run valid = %v: %s", res.body["valid"], res.raw)
	}

	// The same payload through the real write derives the value from the edges.
	created := h.createRecord(f.sourceTable, f.tenant, f.admin, map[string]any{f.duplexField: payload})
	if created.status != http.StatusCreated {
		t.Fatalf("create status = %d: %s", created.status, created.raw)
	}
	recordID, _ := created.body["id"].(string)
	if recordID == "" {
		t.Fatalf("created record has no id: %s", created.raw)
	}

	if got := h.storedDuplex(recordID, forward.ID); !reflect.DeepEqual(got, []string{f.targetA, f.targetB}) {
		t.Fatalf("stored value = %v, want the de-duplicated, ordered set [%s %s]", got, f.targetA, f.targetB)
	}
	if got := h.edgeCount(f.sourceTable, recordID, forward.ID); got != 2 {
		t.Fatalf("forward edges = %d, want 2", got)
	}
	for _, target := range []string{f.targetA, f.targetB} {
		if got := h.edgeCount(f.targetTable, target, mirror.ID); got != 1 {
			t.Fatalf("mirror edges of %s = %d, want 1", target, got)
		}
		if got := h.storedDuplex(target, mirror.ID); !reflect.DeepEqual(got, []string{recordID}) {
			t.Fatalf("mirror snapshot of %s = %v, want [%s]", target, got, recordID)
		}
	}
}
