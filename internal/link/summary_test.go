package link_test

import (
	"context"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/link"
	"github.com/bitnp/onp-backend/internal/query"
)

// summaryOf returns the link summary of one record read through the API.
func (h *harness) summaryOf(res apiResponse, fieldID string) map[string]any {
	h.t.Helper()
	value, ok := linkValue(dataOf(res.body), fieldID)
	if !ok {
		h.t.Fatalf("field %s is not a summary object: %s", fieldID, res.raw)
	}
	return value
}

func TestReadReturnsTheLinkSummary(t *testing.T) {
	h, f := newLinkFixture(t)
	created := h.mustCreate(f.sourceTable, f.tenant, f.admin, map[string]any{f.linkField: f.targetRecord})
	recordID, _ := created["id"].(string)

	res := h.getRecord(f.sourceTable, recordID, f.tenant, f.admin)
	if res.status != http.StatusOK {
		t.Fatalf("get record: %d %s", res.status, res.raw)
	}
	summary := h.summaryOf(res, f.linkField)
	if summary["id"] != f.targetRecord {
		t.Fatalf("id = %v, want %q", summary["id"], f.targetRecord)
	}
	if summary["label"] != f.targetTitle {
		t.Fatalf("label = %v, want %q", summary["label"], f.targetTitle)
	}
	if linkDangling(summary) {
		t.Fatalf("a live target must not be dangling: %s", res.raw)
	}

	// The list path produces the same shape.
	list := h.listRecords(f.sourceTable, f.tenant, f.admin)
	listed := h.summaryOf(apiResponse{body: list.item(0), raw: list.raw}, f.linkField)
	if listed["label"] != f.targetTitle || linkDangling(listed) {
		t.Fatalf("list summary = %v", listed)
	}
}

func TestSummaryFollowsTheTargetRecordLifecycle(t *testing.T) {
	h, f := newLinkFixture(t)
	created := h.mustCreate(f.sourceTable, f.tenant, f.admin, map[string]any{f.linkField: f.targetRecord})
	recordID, _ := created["id"].(string)

	if res := h.delete("/v1/tables/"+f.targetTable+"/records/"+f.targetRecord, f.tenant, f.admin); res.status != http.StatusNoContent {
		t.Fatalf("delete target record: %d %s", res.status, res.raw)
	}
	summary := h.summaryOf(h.getRecord(f.sourceTable, recordID, f.tenant, f.admin), f.linkField)
	if !linkDangling(summary) {
		t.Fatalf("a deleted target must be dangling: %v", summary)
	}
	if label := linkLabel(summary); label != nil {
		t.Fatalf("label = %v, want null for a deleted target", label)
	}
	if summary["id"] != f.targetRecord {
		t.Fatalf("the stored id must survive: %v", summary)
	}

	if res := h.post("/v1/tables/"+f.targetTable+"/records/"+f.targetRecord+"/restore", nil, f.tenant, f.admin); res.status != http.StatusOK {
		t.Fatalf("restore target record: %d %s", res.status, res.raw)
	}
	summary = h.summaryOf(h.getRecord(f.sourceTable, recordID, f.tenant, f.admin), f.linkField)
	if linkDangling(summary) {
		t.Fatalf("a restored target must not be dangling: %v", summary)
	}
	if summary["label"] != f.targetTitle {
		t.Fatalf("label = %v, want %q", summary["label"], f.targetTitle)
	}
}

func TestSummaryFollowsTheTargetTableLifecycle(t *testing.T) {
	h, f := newLinkFixture(t)
	created := h.mustCreate(f.sourceTable, f.tenant, f.admin, map[string]any{f.linkField: f.targetRecord})
	recordID, _ := created["id"].(string)

	if res := h.delete("/v1/tables/"+f.targetTable, f.tenant, f.admin); res.status != http.StatusNoContent {
		t.Fatalf("delete target table: %d %s", res.status, res.raw)
	}
	summary := h.summaryOf(h.getRecord(f.sourceTable, recordID, f.tenant, f.admin), f.linkField)
	if !linkDangling(summary) {
		t.Fatalf("a reference to a deleted table must be dangling: %v", summary)
	}
	if label := linkLabel(summary); label != nil {
		t.Fatalf("label = %v, want null", label)
	}

	if res := h.post("/v1/tables/"+f.targetTable+"/restore", nil, f.tenant, f.admin); res.status != http.StatusOK {
		t.Fatalf("restore target table: %d %s", res.status, res.raw)
	}
	summary = h.summaryOf(h.getRecord(f.sourceTable, recordID, f.tenant, f.admin), f.linkField)
	if linkDangling(summary) || summary["label"] != f.targetTitle {
		t.Fatalf("summary after restore = %v", summary)
	}
}

func TestSummarySurvivesAHardCleanedTarget(t *testing.T) {
	h, f := newLinkFixture(t)
	created := h.mustCreate(f.sourceTable, f.tenant, f.admin, map[string]any{f.linkField: f.targetRecord})
	recordID, _ := created["id"].(string)

	if _, err := h.Pool.Exec(context.Background(), "DELETE FROM records WHERE id=$1", f.targetRecord); err != nil {
		t.Fatalf("hard delete target: %v", err)
	}
	summary := h.summaryOf(h.getRecord(f.sourceTable, recordID, f.tenant, f.admin), f.linkField)
	if !linkDangling(summary) || linkLabel(summary) != nil {
		t.Fatalf("summary of a hard-cleaned target = %v", summary)
	}
	if summary["id"] != f.targetRecord {
		t.Fatalf("the referencing value must not be rewritten: %v", summary)
	}
	if got := h.countRows("SELECT count(*) FROM records WHERE table_id=$1 AND deleted_at IS NULL", f.sourceTable); got != 1 {
		t.Fatalf("the referencing record must survive, count = %d", got)
	}
}

func TestSummaryTrimsTheLabelToTheCallersPermissions(t *testing.T) {
	h, f := newLinkFixture(t)
	created := h.mustCreate(f.sourceTable, f.tenant, f.admin, map[string]any{f.linkField: f.targetRecord})
	recordID, _ := created["id"].(string)
	targetTitle := h.primaryField(f.tenant, f.admin, f.targetTable)

	// (a) No read permission on the target table: the reference is readable,
	// the label is not.
	stranger := h.user(f.tenant, "stranger")
	h.scopedRole(f.tenant, f.admin, f.appID, f.sourceTable, stranger,
		map[string][]string{"record": {"read"}}, nil, nil)
	summary := h.summaryOf(h.getRecord(f.sourceTable, recordID, f.tenant, stranger), f.linkField)
	if summary["id"] != f.targetRecord || linkLabel(summary) != nil || linkDangling(summary) {
		t.Fatalf("summary without target read permission = %v", summary)
	}

	// (b) Read permission on the target table but not on its primary field.
	noLabel := h.user(f.tenant, "nolabel")
	h.scopedRole(f.tenant, f.admin, f.appID, f.sourceTable, noLabel,
		map[string][]string{"record": {"read"}}, nil, nil)
	h.scopedRole(f.tenant, f.admin, f.appID, f.targetTable, noLabel,
		map[string][]string{"record": {"read"}}, nil,
		map[string]any{targetTitle.ID: map[string]any{"read": false}})
	summary = h.summaryOf(h.getRecord(f.sourceTable, recordID, f.tenant, noLabel), f.linkField)
	if linkLabel(summary) != nil {
		t.Fatalf("an unreadable primary field must hide the label: %v", summary)
	}
	if linkDangling(summary) {
		t.Fatalf("the target exists, so it must not be dangling: %v", summary)
	}

	// (c) A row predicate that excludes the target row hides the label too.
	scoped := h.user(f.tenant, "scoped")
	h.scopedRole(f.tenant, f.admin, f.appID, f.sourceTable, scoped,
		map[string][]string{"record": {"read"}}, nil, nil)
	h.scopedRole(f.tenant, f.admin, f.appID, f.targetTable, scoped,
		map[string][]string{"record": {"read"}},
		map[string]any{"field": targetTitle.ID, "op": "eq", "value": "Someone else"}, nil)
	summary = h.summaryOf(h.getRecord(f.sourceTable, recordID, f.tenant, scoped), f.linkField)
	if linkLabel(summary) != nil {
		t.Fatalf("a row outside the predicate must hide the label: %v", summary)
	}
	if linkDangling(summary) {
		t.Fatalf("the row exists, so it must not be dangling: %v", summary)
	}
}

// TestViewMaskedLinkFieldIsNotExpanded covers the ticket 09 path: a view whose
// visible field list hides the relation field must not read the target table.
func TestViewMaskedLinkFieldIsNotExpanded(t *testing.T) {
	h, f := newLinkFixture(t)
	created := h.mustCreate(f.sourceTable, f.tenant, f.admin, map[string]any{f.linkField: f.targetRecord})
	recordID, _ := created["id"].(string)
	primary := h.primaryField(f.tenant, f.admin, f.sourceTable)

	h.counter.reset()
	page, err := h.Runtime.Query.Page(h.ctx(f.tenant, f.admin), f.sourceTable, query.Request{
		Mask: []string{primary.ID},
	})
	if err != nil {
		t.Fatalf("masked page: %v", err)
	}
	if len(page.Items) != 1 || page.Items[0].ID != recordID {
		t.Fatalf("masked page items = %d", len(page.Items))
	}
	if _, present := page.Items[0].Data[f.linkField]; present {
		t.Fatalf("a masked link field must not be returned: %v", page.Items[0].Data)
	}
	if got := len(h.counter.statements()); got != 0 {
		t.Fatalf("a masked relation field must not read the target table, %d statements: %v", got, h.counter.statements())
	}
}

func TestHiddenLinkFieldIsNotExpanded(t *testing.T) {
	h, f := newLinkFixture(t)
	created := h.mustCreate(f.sourceTable, f.tenant, f.admin, map[string]any{f.linkField: f.targetRecord})
	recordID, _ := created["id"].(string)
	hidden := h.user(f.tenant, "hidden")
	h.scopedRole(f.tenant, f.admin, f.appID, f.sourceTable, hidden,
		map[string][]string{"record": {"read"}}, nil,
		map[string]any{f.linkField: map[string]any{"read": false}})

	h.counter.reset()
	res := h.getRecord(f.sourceTable, recordID, f.tenant, hidden)
	if res.status != http.StatusOK {
		t.Fatalf("get record: %d %s", res.status, res.raw)
	}
	if _, present := dataOf(res.body)[f.linkField]; present {
		t.Fatalf("an unreadable link field must be omitted: %s", res.raw)
	}
	if got := len(h.counter.statements()); got != 0 {
		t.Fatalf("a hidden relation field must not read the target table, %d statements: %v", got, h.counter.statements())
	}
}

// seedLinkedRecords inserts count source records that all reference targetID,
// bypassing the write path so the read path can be measured in bulk.
func (h *harness) seedLinkedRecords(f linkFixture, count int) {
	h.t.Helper()
	statement := "INSERT INTO records (id, tenant_id, table_id, data, version, created_at, created_by, updated_at, updated_by) " +
		"SELECT $1 || lpad(g::text, 20, '0'), $2, $3, jsonb_build_object($4::text, $5::text), 1, $6, $7, $6, $7 " +
		"FROM generate_series(1, $8) AS g"
	if _, err := h.Pool.Exec(context.Background(), statement,
		"01SEED", f.tenant, f.sourceTable, f.linkField, f.targetRecord, time.Now().UTC(), f.admin, count); err != nil {
		h.t.Fatalf("seed records: %v", err)
	}
}

func TestSummaryReadsEachTargetTableOnceForAPage(t *testing.T) {
	h, f := newLinkFixture(t)
	const total = 1000
	h.seedLinkedRecords(f, total)

	h.counter.reset()
	res := h.get("/v1/tables/"+f.sourceTable+"/records?limit="+strconv.Itoa(total), f.tenant, f.admin)
	if res.status != http.StatusOK {
		t.Fatalf("list: %d %s", res.status, res.raw)
	}
	items := res.items()
	if len(items) != total {
		t.Fatalf("page holds %d records, want %d", len(items), total)
	}
	statements := h.counter.statements()
	if len(statements) > 2 {
		t.Fatalf("the summary issued %d statements for one target table: %v", len(statements), statements)
	}
	for _, item := range items {
		record, _ := item.(map[string]any)
		summary, ok := linkValue(dataOf(record), f.linkField)
		if !ok || summary["label"] != f.targetTitle || linkDangling(summary) {
			t.Fatalf("summary of a seeded record = %v", summary)
		}
	}
}

func TestSummaryCostDoesNotGrowWithPageSize(t *testing.T) {
	h, f := newLinkFixture(t)
	const total = 200
	h.seedLinkedRecords(f, total)

	h.counter.reset()
	if res := h.get("/v1/tables/"+f.sourceTable+"/records?limit=1", f.tenant, f.admin); res.status != http.StatusOK {
		t.Fatalf("single page: %d %s", res.status, res.raw)
	}
	single := len(h.counter.statements())

	h.counter.reset()
	if res := h.get("/v1/tables/"+f.sourceTable+"/records?limit="+strconv.Itoa(total), f.tenant, f.admin); res.status != http.StatusOK {
		t.Fatalf("full page: %d %s", res.status, res.raw)
	}
	full := len(h.counter.statements())
	if single != full {
		t.Fatalf("statement count grew with the page: %d for one record, %d for %d", single, full, total)
	}
}

var _ = link.Summary{}
