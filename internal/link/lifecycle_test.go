package link_test

import (
	"net/http"
	"testing"
)

func TestDeletedLinkFieldArchivesAndRestoresItsValues(t *testing.T) {
	h, f := newLinkFixture(t)
	second := h.titleRecord(f.targetTable, f.tenant, f.admin, "Beta")
	first, _ := h.mustCreate(f.sourceTable, f.tenant, f.admin, map[string]any{f.linkField: f.targetRecord})["id"].(string)
	secondRecord, _ := h.mustCreate(f.sourceTable, f.tenant, f.admin, map[string]any{f.linkField: second})["id"].(string)

	if res := h.delete("/v1/tables/"+f.sourceTable+"/fields/"+f.linkField, f.tenant, f.admin); res.status != http.StatusNoContent {
		t.Fatalf("delete field: %d %s", res.status, res.raw)
	}
	// The archived values keep the stored ids.
	archived := h.countRows(
		"SELECT count(*) FROM deleted_field_values v JOIN deleted_fields d ON d.id = v.deleted_field_id "+
			"WHERE d.table_id=$1 AND d.field_id=$2",
		f.sourceTable, f.linkField)
	if archived != 2 {
		t.Fatalf("archived values = %d, want 2", archived)
	}
	if _, present := h.recordData(first)[f.linkField]; present {
		t.Fatal("a deleted field must be removed from the stored values")
	}

	if res := h.post("/v1/tables/"+f.sourceTable+"/fields/"+f.linkField+"/restore", nil, f.tenant, f.admin); res.status != http.StatusOK {
		t.Fatalf("restore field: %d %s", res.status, res.raw)
	}
	if got := h.recordData(first)[f.linkField]; got != f.targetRecord {
		t.Fatalf("restored value = %v, want %q", got, f.targetRecord)
	}
	if got := h.recordData(secondRecord)[f.linkField]; got != second {
		t.Fatalf("restored value = %v, want %q", got, second)
	}
	summary := h.summaryOf(h.getRecord(f.sourceTable, first, f.tenant, f.admin), f.linkField)
	if summary["label"] != f.targetTitle || linkDangling(summary) {
		t.Fatalf("summary after restore = %v", summary)
	}
}

func TestRestoredLinkFieldFollowsTheTargetTableState(t *testing.T) {
	h, f := newLinkFixture(t)
	record, _ := h.mustCreate(f.sourceTable, f.tenant, f.admin, map[string]any{f.linkField: f.targetRecord})["id"].(string)

	if res := h.delete("/v1/tables/"+f.targetTable, f.tenant, f.admin); res.status != http.StatusNoContent {
		t.Fatalf("delete target table: %d %s", res.status, res.raw)
	}
	if res := h.delete("/v1/tables/"+f.sourceTable+"/fields/"+f.linkField, f.tenant, f.admin); res.status != http.StatusNoContent {
		t.Fatalf("delete field: %d %s", res.status, res.raw)
	}
	// Restoring the definition must not require a live target: the field comes
	// back and reports its references as dangling.
	if res := h.post("/v1/tables/"+f.sourceTable+"/fields/"+f.linkField+"/restore", nil, f.tenant, f.admin); res.status != http.StatusOK {
		t.Fatalf("restore field: %d %s", res.status, res.raw)
	}
	summary := h.summaryOf(h.getRecord(f.sourceTable, record, f.tenant, f.admin), f.linkField)
	if !linkDangling(summary) || linkLabel(summary) != nil {
		t.Fatalf("summary with a deleted target table = %v", summary)
	}

	if res := h.post("/v1/tables/"+f.targetTable+"/restore", nil, f.tenant, f.admin); res.status != http.StatusOK {
		t.Fatalf("restore target table: %d %s", res.status, res.raw)
	}
	summary = h.summaryOf(h.getRecord(f.sourceTable, record, f.tenant, f.admin), f.linkField)
	if linkDangling(summary) || summary["label"] != f.targetTitle {
		t.Fatalf("summary after the target table came back = %v", summary)
	}
}
