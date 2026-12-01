// The M2 milestone acceptance run, part 3: the data in/out and retrieval steps of
// spec §9.1 — CSV dry run, import and xlsx export, bidirectional relations with a lookup,
// search with aggregation, and the job lifecycle with artifact retention.
package app_test

import (
	"bytes"
	"context"
	"github.com/bitnp/onp-backend/internal/testutil"
	"github.com/xuri/excelize/v2"
	"net/http"
	"testing"
	"time"
)

// TestM2Step6CsvDryRunImportAndXlsxExport is step six of spec §9.1: an upload is
// first a dry run that reports the failing row and writes nothing, then a
// confirmed import that writes every row in one transaction, and the table can be
// handed back as an xlsx whose numbers and dates keep their native types.
func TestM2Step6CsvDryRunImportAndXlsxExport(t *testing.T) {
	run := newM2Run(t)
	table := run.newM2Table()
	imports := "/v1/tables/" + table.tableID + "/imports"

	// The first file has one row the number column cannot express. The dry run
	// validates every row through the real write path and reports the row number,
	// the column and the reason.
	broken := csvFile("标题,工作量,开始日期",
		"任务甲,1,2025-01-02",
		"任务乙,不是数字,2025-01-03",
		"任务丙,3,2025-01-04")
	dry := run.owner.upload(imports, "tasks.csv", broken, map[string]string{"format": "csv", "dry_run": "true"})
	if dry.status != http.StatusAccepted {
		t.Fatalf("the dry run upload = %d, want 202: %s", dry.status, dry.raw)
	}
	dryJob := run.owner.waitJob(dry.id())
	if got := m2String(t, dryJob, "status"); got != "succeeded" {
		t.Fatalf("the dry run finished as %q: %v", got, dryJob)
	}
	result := m2Object(t, dryJob, "result")
	if got := m2Float(t, result, "error_count"); got != 1 {
		t.Fatalf("the dry run reports %v rejected rows, want 1: %v", got, result)
	}
	if got := m2Float(t, result, "rows"); got != 3 {
		t.Fatalf("the dry run read %v rows, want 3: %v", got, result)
	}
	report := csvTable(t, run.owner.download(m2String(t, dryJob, "download_url")))
	if len(report) != 1 {
		t.Fatalf("the dry run report has %d rows, want the one rejected row: %v", len(report), report)
	}
	if got := report[0]["row"]; got != "2" {
		t.Fatalf("the report names row %q, want the second data row", got)
	}
	if got := report[0]["column"]; got != "工作量" {
		t.Fatalf("the report names column %q, want 工作量", got)
	}
	if got := report[0]["code"]; got != "validation.invalid" {
		t.Fatalf("the report names code %q, want validation.invalid", got)
	}
	if got := len(run.owner.do(http.MethodGet, "/v1/tables/"+table.tableID+"/records", nil).must(http.StatusOK).items()); got != 0 {
		t.Fatalf("the dry run wrote %d records, want 0", got)
	}

	// The corrected file is imported for real: three rows, one transaction.
	fixed := csvFile("标题,工作量,开始日期",
		"任务甲,1,2025-01-02",
		"任务乙,2,2025-01-03",
		"任务丙,3,2025-01-04")
	accepted := run.owner.upload(imports, "tasks.csv", fixed, map[string]string{"format": "csv"})
	if accepted.status != http.StatusAccepted {
		t.Fatalf("the import upload = %d, want 202: %s", accepted.status, accepted.raw)
	}
	importJob := run.owner.waitJob(accepted.id())
	if got := m2String(t, importJob, "status"); got != "succeeded" {
		t.Fatalf("the import finished as %q: %v", got, importJob)
	}
	imported := run.owner.do(http.MethodGet, "/v1/tables/"+table.tableID+"/records", nil).must(http.StatusOK)
	if got := len(imported.items()); got != 3 {
		t.Fatalf("the table holds %d records after the import, want 3: %s", got, imported.raw)
	}
	if got := len(run.auditRows("import.submit")); got != 2 {
		t.Fatalf("import.submit audit rows = %d, want one per upload (2)", got)
	}
	if got := len(run.auditRows("import.succeed")); got < 2 {
		t.Fatalf("import.succeed audit rows = %d, want one per finished upload", got)
	}

	// The export hands the table back as a workbook: the number column stays a
	// number, the date column keeps a date format, and the header is bold.
	export := run.owner.do(http.MethodPost, "/v1/tables/"+table.tableID+"/exports", map[string]any{
		"format": "xlsx",
	}).must(http.StatusAccepted)
	exported := run.owner.waitJob(export.id())
	if got := m2String(t, exported, "status"); got != "succeeded" {
		t.Fatalf("the xlsx export finished as %q: %v", got, exported)
	}
	book, err := excelize.OpenReader(bytes.NewReader(run.owner.download(m2String(t, exported, "download_url"))))
	if err != nil {
		t.Fatalf("open the exported workbook: %v", err)
	}
	defer book.Close()
	sheet := book.GetSheetName(0)
	rows, err := book.GetRows(sheet)
	if err != nil {
		t.Fatalf("read the exported rows: %v", err)
	}
	if len(rows) != 4 {
		t.Fatalf("the workbook has %d rows, want header plus three records: %v", len(rows), rows)
	}
	column := map[string]int{}
	for index, name := range rows[0] {
		column[name] = index + 1
	}
	headerStyle, err := book.GetCellStyle(sheet, "A1")
	if err != nil {
		t.Fatalf("read the header style: %v", err)
	}
	style, err := book.GetStyle(headerStyle)
	if err != nil {
		t.Fatalf("read the header style body: %v", err)
	}
	if style.Font == nil || !style.Font.Bold {
		t.Fatalf("the header row is not bold: %+v", style.Font)
	}
	axis := func(name string, row int) string {
		t.Helper()
		cell, err := excelize.CoordinatesToCellName(column[name], row)
		if err != nil {
			t.Fatalf("name the cell of %s: %v", name, err)
		}
		return cell
	}
	amount := axis("工作量", 2)
	if kind, err := book.GetCellType(sheet, amount); err != nil || kind == excelize.CellTypeSharedString {
		t.Fatalf("the 工作量 cell is %v (err %v), want a numeric cell", kind, err)
	}
	if raw, _ := book.GetCellValue(sheet, amount, excelize.Options{RawCellValue: true}); raw != "1" {
		t.Fatalf("the 工作量 cell holds %q, want the numeric 1", raw)
	}
	date := axis("开始日期", 2)
	dateStyleID, err := book.GetCellStyle(sheet, date)
	if err != nil {
		t.Fatalf("read the date style: %v", err)
	}
	dateStyle, err := book.GetStyle(dateStyleID)
	if err != nil {
		t.Fatalf("read the date style body: %v", err)
	}
	if dateStyle.CustomNumFmt == nil || *dateStyle.CustomNumFmt != "yyyy-mm-dd" {
		t.Fatalf("the date cell carries %v, want the yyyy-mm-dd format", dateStyle.CustomNumFmt)
	}
	if formatted, _ := book.GetCellValue(sheet, date); formatted != "2025-01-02" {
		t.Fatalf("the date cell renders %q, want 2025-01-02", formatted)
	}
}

// m2Field is one field of a table as the fields endpoint reports it.
type m2Field struct {
	ID       string         `json:"id"`
	Name     string         `json:"name"`
	Type     string         `json:"type"`
	Property map[string]any `json:"property"`
}

// fields lists the fields of one table.
func (r *m2Run) fields(tableID string) []m2Field {
	r.t.Helper()
	res := r.owner.do(http.MethodGet, "/v1/tables/"+tableID+"/fields", nil).must(http.StatusOK)
	out := make([]m2Field, 0, len(res.items()))
	for _, item := range res.items() {
		property, _ := item["property"].(map[string]any)
		out = append(out, m2Field{
			ID: m2String(r.t, item, "id"), Name: m2String(r.t, item, "name"),
			Type: m2String(r.t, item, "type"), Property: property,
		})
	}
	return out
}

// fieldByID returns one field of a table.
func (r *m2Run) fieldByID(tableID, fieldID string) m2Field {
	r.t.Helper()
	for _, field := range r.fields(tableID) {
		if field.ID == fieldID {
			return field
		}
	}
	r.t.Fatalf("the table %s has no field %s", tableID, fieldID)
	return m2Field{}
}

// TestM2Step7RelationsAndLookup is step seven of spec §9.1: a bidirectional
// relation creates its mirror field on the other table, a lookup reads one field
// of the related row without storing it, and the filter can select by the looked
// up value while a sort over it is refused.
func TestM2Step7RelationsAndLookup(t *testing.T) {
	run := newM2Run(t)
	table := run.newM2Table()
	customers := run.owner.do(http.MethodPost, "/v1/apps/"+table.appID+"/tables", map[string]any{
		"name": "客户",
		"fields": []map[string]any{
			{"name": "等级", "type": "text"},
		},
	}).must(http.StatusCreated)
	customerTableID := customers.id()
	// The primary field of a table is the one named like its index column; the
	// level column is the text the lookup reads.
	var customerTitle, customerLevel string
	for _, field := range run.fields(customerTableID) {
		switch field.Name {
		case "等级":
			customerLevel = field.ID
		case "标题":
			customerTitle = field.ID
		}
	}
	if customerTitle == "" || customerLevel == "" {
		t.Fatalf("the customer table is missing its text columns: %+v", run.fields(customerTableID))
	}
	alpha := m2String(t, run.record(customerTableID, map[string]any{customerTitle: "客户甲", customerLevel: "重点"}), "id")
	beta := m2String(t, run.record(customerTableID, map[string]any{customerTitle: "客户乙", customerLevel: "普通"}), "id")

	// A bidirectional relation installs its mirror field on the other table in
	// the same transaction.
	relation := run.owner.do(http.MethodPost, "/v1/tables/"+table.tableID+"/fields", map[string]any{
		"name": "关联客户", "type": "duplex_link",
		"property": map[string]any{"target_table_id": customerTableID},
	}).must(http.StatusCreated)
	relationID := relation.id()
	mirror := ""
	for _, field := range run.fields(customerTableID) {
		if symmetry, _ := field.Property["symmetry_of"].(string); symmetry == relationID {
			mirror = field.ID
		}
	}
	if mirror == "" {
		t.Fatalf("the relation installed no mirror field on the customer table: %+v", run.fields(customerTableID))
	}
	if got := run.fieldByID(customerTableID, mirror).Property["target_table_id"]; got != table.tableID {
		t.Fatalf("the mirror points at table %v, want %q", got, table.tableID)
	}

	// The relation cell names the related rows; the other side sees the link
	// without the first table being touched again.
	taskA := run.record(table.tableID, map[string]any{table.title: "任务甲"})
	taskAID := m2String(t, taskA, "id")
	run.record(table.tableID, map[string]any{table.title: "任务乙"})
	run.owner.do(http.MethodPatch, "/v1/tables/"+table.tableID+"/records/"+taskAID, map[string]any{
		"data": map[string]any{relationID: []string{alpha}}, "version": 1,
	}).must(http.StatusOK)
	reverse := run.recordData(customerTableID, alpha)
	related, _ := reverse[mirror].([]any)
	if len(related) != 1 {
		t.Fatalf("the customer sees %v related rows, want the one task: %v", reverse[mirror], reverse)
	}
	summary, _ := related[0].(map[string]any)
	if got := m2String(t, summary, "id"); got != taskAID {
		t.Fatalf("the reverse cell points at %q, want %q", got, taskAID)
	}

	// The lookup reads one field of the related row at read time and stores
	// nothing.
	lookup := run.owner.do(http.MethodPost, "/v1/tables/"+table.tableID+"/fields", map[string]any{
		"name": "客户等级", "type": "lookup",
		"property": map[string]any{"link_field_id": relationID, "target_field_id": customerLevel},
	}).must(http.StatusCreated)
	lookupID := lookup.id()
	// A bidirectional relation is multi-valued, so its lookup renders one entry
	// per related row.
	values, _ := run.recordData(table.tableID, taskAID)[lookupID].([]any)
	if len(values) != 1 {
		t.Fatalf("the lookup cell of the related task is %v, want one entry", run.recordData(table.tableID, taskAID)[lookupID])
	}
	cell, _ := values[0].(map[string]any)
	if got := m2String(t, cell, "value"); got != "重点" {
		t.Fatalf("the lookup reads %q, want 重点: %v", got, cell)
	}
	if got := m2String(t, cell, "id"); got != alpha {
		t.Fatalf("the lookup names the target record %q, want %q", got, alpha)
	}
	if dangling, _ := cell["dangling"].(bool); dangling {
		t.Fatalf("a live relation reports a dangling lookup: %v", cell)
	}
	// The unlinked task reads no value at all, which is what makes the filter
	// above meaningful.
	if got := run.recordData(table.tableID, m2String(t, run.record(table.tableID, map[string]any{table.title: "任务丙"}), "id"))[lookupID]; got != nil {
		t.Fatalf("an unlinked task reads %v, want no lookup value", got)
	}

	// Filtering by the looked up value selects the rows behind the relation.
	selected := run.owner.do(http.MethodPost, "/v1/tables/"+table.tableID+"/records:query", map[string]any{
		"filter": map[string]any{"and": []map[string]any{
			{"field": lookupID, "op": "eq", "value": "重点"},
		}},
	}).must(http.StatusOK)
	if got := m2RecordIDs(t, selected.items()); !m2Equal([]string{taskAID}, got) {
		t.Fatalf("the lookup filter selected %v, want only %q: %s", got, taskAID, selected.raw)
	}

	// A lookup has no stored value to sort on, so a sort over it is refused
	// instead of becoming a slow query.
	sorted := run.owner.do(http.MethodPost, "/v1/tables/"+table.tableID+"/records:query", map[string]any{
		"sort": []map[string]any{{"field": lookupID, "direction": "asc"}},
	})
	if code := sorted.mustFail(http.StatusUnprocessableEntity); code != "validation.sort_not_supported" {
		t.Fatalf("sorting by a lookup = %q, want validation.sort_not_supported", code)
	}
	aggregated := run.owner.do(http.MethodPost, "/v1/tables/"+table.tableID+"/records:aggregate", map[string]any{
		"group_by": []string{lookupID},
		"metrics":  []map[string]any{{"fn": "count"}},
	})
	if code := aggregated.mustFail(http.StatusUnprocessableEntity); code != "validation.aggregate_not_supported" {
		t.Fatalf("grouping by a lookup = %q, want validation.aggregate_not_supported", code)
	}

	// A lookup resolves exactly one hop: reading a lookup through another lookup
	// is a chain and is refused at definition time.
	chain := run.owner.do(http.MethodPost, "/v1/tables/"+customerTableID+"/fields", map[string]any{
		"name": "任务客户等级", "type": "lookup",
		"property": map[string]any{"link_field_id": mirror, "target_field_id": lookupID},
	})
	if code := chain.mustFail(http.StatusUnprocessableEntity); code != "validation.link_depth_exceeded" {
		t.Fatalf("a lookup of a lookup = %q, want validation.link_depth_exceeded", code)
	}

	// The lookup cell is server assigned: a client write to it is refused.
	readonly := run.owner.do(http.MethodPatch, "/v1/tables/"+table.tableID+"/records/"+taskAID, map[string]any{
		"data": map[string]any{lookupID: "手写"}, "version": 2,
	})
	if code := readonly.mustFail(http.StatusUnprocessableEntity); code != "field.readonly" {
		t.Fatalf("writing a lookup cell = %q, want field.readonly", code)
	}

	// Deleting the forward field removes the mirror: the relation is one object
	// in two places, not two definitions that must be kept in step.
	run.owner.do(http.MethodDelete, "/v1/tables/"+table.tableID+"/fields/"+relationID, nil).must(http.StatusNoContent)
	for _, field := range run.fields(customerTableID) {
		if field.ID == mirror {
			t.Fatalf("the mirror field survived the deletion of its forward field: %+v", field)
		}
	}
	if got := run.recordData(customerTableID, beta)[mirror]; got != nil {
		t.Fatalf("the unlinked customer shows %v related rows, want none", got)
	}
}

// TestM2Step8SearchAndAggregate is step eight of spec §9.1: a Chinese keyword finds
// the row that carries it and comes back with a highlight fragment, a proper noun
// that the segmenter knows keeps its characters, a natural-language question does
// not collapse to no terms, and a two-dimensional aggregate reports the numbers a
// hand count produces.
func TestM2Step8SearchAndAggregate(t *testing.T) {
	run := newM2Run(t)
	table := run.newM2Table()
	rows := []struct {
		title, stage, start, amount string
	}{
		{"网协维枢上线准备", "opt-todo", "2025-01-01", "10"},
		{"网协维枢培训材料", "opt-todo", "2025-01-01", "20"},
		{"报销申请流程说明", "opt-doing", "2025-01-02", "30"},
		{"年度预算复核", "opt-done", "2025-01-01", "40"},
	}
	titles := make(map[string]string, len(rows))
	for _, row := range rows {
		created := run.record(table.tableID, map[string]any{
			table.title: row.title, table.stage: row.stage,
			table.start: row.start, table.amount: row.amount,
		})
		titles[row.title] = m2String(t, created, "id")
	}
	search := func(query string) m2Response {
		return run.owner.do(http.MethodGet, "/v1/tables/"+table.tableID+"/records:search?q="+query, nil)
	}

	// A name the business uses is one term, not a bag of single characters.
	horn := search("网协维枢").must(http.StatusOK)
	if got := len(horn.items()); got != 2 {
		t.Fatalf("searching 网协维枢 returned %d records, want the two that carry it: %s", got, horn.raw)
	}
	highlights := horn.object("highlights")
	for _, item := range horn.items() {
		id := m2String(t, item, "id")
		entry, _ := highlights[id].(map[string]any)
		if len(entry) == 0 {
			t.Fatalf("the hit %s carries no highlight: %s", id, horn.raw)
		}
		fragments, _ := entry[table.title].([]any)
		if len(fragments) == 0 {
			t.Fatalf("the hit %s carries no fragment of the matched field: %s", id, horn.raw)
		}
	}

	// A question is not a conjunction of every character: the segmenter drops the
	// interrogative part and the remaining terms still find the row.
	question := search("怎么申请报销").must(http.StatusOK)
	if got := m2RecordIDs(t, question.items()); !m2Equal([]string{titles["报销申请流程说明"]}, got) {
		t.Fatalf("the question matched %v, want the reimbursement row only: %s", got, question.raw)
	}
	empty := search("")
	if code := empty.mustFail(http.StatusUnprocessableEntity); code != "validation.search_query_empty" {
		t.Fatalf("an empty query = %q, want validation.search_query_empty", code)
	}

	// Two group dimensions and two metrics: the buckets are the distinct
	// (stage, start) pairs and the counts and sums are the hand computed ones.
	aggregate := run.owner.do(http.MethodPost, "/v1/tables/"+table.tableID+"/records:aggregate", map[string]any{
		"group_by": []string{table.stage, table.start},
		"metrics": []map[string]any{
			{"fn": "count"},
			{"field": table.amount, "fn": "sum"},
		},
	}).must(http.StatusOK)
	buckets := aggregate.objects("buckets")
	type bucketKey struct{ stage, day string }
	want := map[bucketKey]struct{ count, sum float64 }{
		{"opt-todo", "2025-01-01"}:  {2, 30},
		{"opt-doing", "2025-01-02"}: {1, 30},
		{"opt-done", "2025-01-01"}:  {1, 40},
	}
	if len(buckets) != len(want) {
		t.Fatalf("the aggregate returned %d buckets, want %d: %s", len(buckets), len(want), aggregate.raw)
	}
	for _, bucket := range buckets {
		key := m2Object(t, bucket, "key")
		id := bucketKey{m2String(t, key, table.stage), m2String(t, key, table.start)}
		expected, known := want[id]
		if !known {
			t.Fatalf("the aggregate reported the unexpected group %v: %s", id, aggregate.raw)
		}
		metrics := m2Object(t, bucket, "metrics")
		if got := m2Float(t, metrics, "count"); got != expected.count {
			t.Fatalf("group %v counts %v rows, want %v", id, got, expected.count)
		}
		if got := m2Float(t, metrics, "sum:"+table.amount); got != expected.sum {
			t.Fatalf("group %v sums to %v, want %v: %v", id, got, expected.sum, metrics)
		}
		delete(want, id)
	}
	if len(want) != 0 {
		t.Fatalf("the aggregate missed the groups %v", want)
	}
	if truncated, _ := aggregate.body["truncated"].(bool); truncated {
		t.Fatalf("a four bucket aggregate reports truncation: %s", aggregate.raw)
	}
}

// TestM2Step9JobLifecycleAndArtifactRetention keeps the operational contract of
// the asynchronous surface (spec D6.1/D6.2, §9.1 item 40): a terminal task can no
// longer be cancelled or retried, an unknown task or artifact is a 404, a queued
// task can be cancelled before a worker reaches it, and an artifact stops being
// downloadable once it is older than the seven day window.
func TestM2Step9JobLifecycleAndArtifactRetention(t *testing.T) {
	clk := &m2Clock{}
	run := newM2RunWith(t, clk)
	table := run.newM2Table()
	run.record(table.tableID, map[string]any{table.title: "导出对象"})

	export := run.owner.do(http.MethodPost, "/v1/tables/"+table.tableID+"/exports", map[string]any{
		"format": "csv",
	}).must(http.StatusAccepted)
	finished := run.owner.waitJob(export.id())
	if got := m2String(t, finished, "status"); got != "succeeded" {
		t.Fatalf("the export finished as %q: %v", got, finished)
	}
	url := m2String(t, finished, "download_url")
	if url == "" {
		t.Fatalf("the finished export advertises no download: %v", finished)
	}
	run.owner.download(url)

	// A finished task is a final state: cancelling or retrying it is refused
	// instead of quietly rewriting its history.
	if code := run.owner.do(http.MethodPost, "/v1/jobs/"+export.id()+"/cancel", nil).mustFail(http.StatusConflict); code != "job.not_cancellable" {
		t.Fatalf("cancelling a finished task = %q, want job.not_cancellable", code)
	}
	if code := run.owner.do(http.MethodPost, "/v1/jobs/"+export.id()+"/retry", nil).mustFail(http.StatusConflict); code != "job.not_retryable" {
		t.Fatalf("retrying a finished task = %q, want job.not_retryable", code)
	}

	// An unknown identifier is the documented 404 of both resources, never a
	// 500 or an empty success.
	unknown := "01JZZZZZZZZZZZZZZZZZZZZZZZ"
	if code := run.owner.do(http.MethodGet, "/v1/jobs/"+unknown, nil).mustFail(http.StatusNotFound); code != "job.not_found" {
		t.Fatalf("reading an unknown task = %q, want job.not_found", code)
	}
	if code := run.owner.do(http.MethodGet, "/v1/artifacts/"+unknown+"/content", nil).mustFail(http.StatusNotFound); code != "artifact.not_found" {
		t.Fatalf("downloading an unknown artifact = %q, want artifact.not_found", code)
	}

	// Past the retention window the artifact is gone while the task stays
	// readable: the record of what happened outlives the bytes it produced.
	// Travel past the window and run the sweep the maintenance loop runs; the
	// session is renewed because a token is only valid for its own fifteen
	// minutes of acceptance time.
	clk.advance(8 * 24 * time.Hour)
	if _, err := run.stack.Runtime.Jobs.Expire(context.Background()); err != nil {
		t.Fatalf("run the retention sweep: %v", err)
	}
	run.owner = run.anonymous().signIn(m2TenantAdminName, testutil.DefaultPassword)
	expired := run.owner.do(http.MethodGet, url, nil)
	if code := expired.mustFail(http.StatusGone); code != "artifact.expired" {
		t.Fatalf("downloading an expired artifact = %q, want artifact.expired", code)
	}
	after := run.owner.do(http.MethodGet, "/v1/exports/"+export.id(), nil).must(http.StatusOK)
	if got := after.text("download_url"); got != "" {
		t.Fatalf("the expired export still advertises %q", got)
	}

	// A queued task can be cancelled before a worker reaches it. Stopping the
	// pool is how the case owns that window deterministically: the upload is
	// accepted, nothing consumes it, and the cancel wins.
	run.stack.Runtime.Jobs.Close()
	pending := run.owner.upload("/v1/tables/"+table.tableID+"/imports", "late.csv",
		csvFile("标题", "迟到的任务"), map[string]string{"format": "csv"})
	if pending.status != http.StatusAccepted {
		t.Fatalf("the queued upload = %d, want 202: %s", pending.status, pending.raw)
	}
	cancelled := run.owner.do(http.MethodPost, "/v1/jobs/"+pending.id()+"/cancel", nil).must(http.StatusOK)
	if got := cancelled.text("status"); got != "cancelled" {
		t.Fatalf("the cancelled task reports %q: %s", got, cancelled.raw)
	}
	if code := run.owner.do(http.MethodPost, "/v1/jobs/"+pending.id()+"/cancel", nil).mustFail(http.StatusConflict); code != "job.not_cancellable" {
		t.Fatalf("cancelling a cancelled task = %q, want job.not_cancellable", code)
	}
	// The import never ran, so the table still holds only the exported record.
	if got := len(run.owner.do(http.MethodGet, "/v1/tables/"+table.tableID+"/records", nil).must(http.StatusOK).items()); got != 1 {
		t.Fatalf("the table holds %d records after a cancelled import, want 1", got)
	}
}
