package audit_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/clock"
	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/jobs"
	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/bitnp/onp-backend/internal/testutil"
	"github.com/jackc/pgx/v5"
)

// asyncHarness is the assembled application with the job workers running: the
// asynchronous audit export is only observable end to end.
type asyncHarness struct {
	t      *testing.T
	stack  *testutil.Stack
	tenant *testutil.TenantRef
}

func newAsyncHarness(t *testing.T) *asyncHarness {
	t.Helper()
	t.Setenv("ARTIFACT_DIR", t.TempDir())
	clk := &clock.Fixed{T: time.Now().UTC().Truncate(time.Second)}
	stack := testutil.NewStackWith(t, testutil.StackOptions{Clock: clk})
	ctx, cancel := context.WithCancel(context.Background())
	stack.Runtime.Jobs.Start(ctx)
	t.Cleanup(cancel)
	return &asyncHarness{t: t, stack: stack, tenant: stack.Seed().Tenant()}
}

// auditCtx is the tenant context of the seeded administrator.
func (h *asyncHarness) auditCtx() context.Context {
	ctx := reqctx.WithTenantID(context.Background(), h.tenant.TenantID)
	return reqctx.WithUserID(ctx, h.tenant.UserID)
}

// seed writes one audit entry through the production sink, which is the only
// supported way an audit row enters the database.
func (h *asyncHarness) seed(action, resourceID string) {
	h.t.Helper()
	ctx := h.auditCtx()
	err := db.InTx(ctx, h.stack.Pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		return h.stack.Runtime.Audit.Record(ctx, tx, ports.AuditEvent{
			TenantID: h.tenant.TenantID, ActorID: h.tenant.UserID,
			Action: action, ResourceType: "table", ResourceID: resourceID,
		})
	})
	if err != nil {
		h.t.Fatalf("seed audit %s: %v", action, err)
	}
}

func (h *asyncHarness) do(method, path string, body any) *http.Response {
	h.t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			h.t.Fatalf("encode body: %v", err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, h.stack.Server.URL+path, reader)
	if err != nil {
		h.t.Fatalf("build request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	// The seeded administrator carries the tenant_admin scope through the test
	// bridge; the audit administration surface authorizes on that scope.
	req.Header.Set(testutil.HeaderTenant, h.tenant.TenantID+":"+h.tenant.UserID)
	req.Header.Set(testutil.HeaderScopes, "tenant_admin")
	res, err := h.stack.Client().Do(req)
	if err != nil {
		h.t.Fatalf("%s %s: %v", method, path, err)
	}
	return res
}

func (h *asyncHarness) read(res *http.Response) []byte {
	h.t.Helper()
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		h.t.Fatalf("read body: %v", err)
	}
	return body
}

// TestAsyncAuditExportMatchesTheSynchronousCsv is the acceptance case of
// F-PLT-005: the task produces a CSV artifact with the same filter as the
// synchronous export, and the two files agree row for row.
func TestAsyncAuditExportMatchesTheSynchronousCsv(t *testing.T) {
	h := newAsyncHarness(t)
	h.seed("table.create", "table-1")
	h.seed("table.create", "table-2")
	h.seed("table.update", "table-1")

	sync := h.do(http.MethodGet, "/v1/admin/audit/export?action=table.create", nil)
	if sync.StatusCode != http.StatusOK {
		t.Fatalf("synchronous export = %d %s", sync.StatusCode, h.read(sync))
	}
	syncCSV := h.read(sync)
	if rows := bytes.Count(syncCSV, []byte("\n")); rows < 3 {
		t.Fatalf("synchronous export has %d lines, want the header and the two rows: %s", rows, syncCSV)
	}

	res := h.do(http.MethodPost, "/v1/admin/audit/exports", map[string]any{"action": "table.create"})
	if res.StatusCode != http.StatusAccepted {
		t.Fatalf("async submit = %d %s", res.StatusCode, h.read(res))
	}
	var job struct {
		ID   string `json:"id"`
		Type string `json:"type"`
	}
	if err := json.Unmarshal(h.read(res), &job); err != nil {
		t.Fatalf("decode job: %v", err)
	}
	if job.Type != "audit_export" {
		t.Fatalf("job type = %q, want audit_export", job.Type)
	}

	status := h.waitJob(job.ID)
	if status.Status != "succeeded" {
		t.Fatalf("async job = %+v, want succeeded", status)
	}
	if status.DownloadURL == "" {
		t.Fatalf("async job produced no artifact: %+v", status)
	}
	download := h.do(http.MethodGet, status.DownloadURL, nil)
	if download.StatusCode != http.StatusOK {
		t.Fatalf("artifact download = %d %s", download.StatusCode, h.read(download))
	}
	if got := download.Header.Get("Content-Type"); got != "text/csv; charset=utf-8" {
		t.Fatalf("artifact content type = %q, want text/csv", got)
	}
	asyncCSV := h.read(download)

	if !bytes.Equal(syncCSV, asyncCSV) {
		t.Fatalf("the asynchronous export differs from the synchronous one:\nsync=%s\nasync=%s", syncCSV, asyncCSV)
	}

	// The export itself is audited like the synchronous one.
	var exported int
	if err := h.stack.Pool.QueryRow(h.auditCtx(), `SELECT count(*) FROM audit_logs WHERE action='audit.export' AND tenant_id=$1`,
		h.tenant.TenantID).Scan(&exported); err != nil {
		t.Fatalf("count audit.export: %v", err)
	}
	if exported < 2 {
		t.Fatalf("audit.export rows = %d, want the synchronous and the asynchronous run", exported)
	}
}

// TestAsyncAuditExportRequiresAdminScope keeps the administration boundary: a
// tenant member cannot start the export.
func TestAsyncAuditExportRequiresAdminScope(t *testing.T) {
	h := newAsyncHarness(t)
	req, err := http.NewRequest(http.MethodPost, h.stack.Server.URL+"/v1/admin/audit/exports", bytes.NewReader([]byte("{}")))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(testutil.HeaderTenant, h.tenant.TenantID+":"+h.tenant.UserID)
	req.Header.Set(testutil.HeaderScopes, "member")
	res, err := h.stack.Client().Do(req)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	body := h.read(res)
	if res.StatusCode != http.StatusForbidden {
		t.Fatalf("member async export = %d %s, want 403", res.StatusCode, body)
	}
	var envelope struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		t.Fatalf("decode error: %v", err)
	}
	if envelope.Error.Code != "scope.insufficient" {
		t.Fatalf("error code = %q, want scope.insufficient", envelope.Error.Code)
	}
}

// TestAsyncAuditExportFailsAndIsAudited locks the failure path: a job whose
// filter cannot be read back ends failed and leaves a job.fail audit entry.
func TestAsyncAuditExportFailsAndIsAudited(t *testing.T) {
	h := newAsyncHarness(t)
	ctx := reqctx.WithTenantID(context.Background(), h.tenant.TenantID)
	ctx = reqctx.WithUserID(ctx, h.tenant.UserID)
	// A job whose parameters carry no resolved filter is exactly what a
	// partially written task row looks like; it must fail instead of exporting
	// every tenant's log.
	job, err := h.stack.Runtime.Jobs.Submit(ctx, jobs.SubmitInput{
		Type: jobs.KindAuditExport, Params: map[string]any{"format": "csv"},
	})
	if err != nil {
		t.Fatalf("submit job: %v", err)
	}
	status := h.waitJob(job.ID)
	if status.Status != "failed" {
		t.Fatalf("job = %+v, want failed", status)
	}
	var failed int
	if err := h.stack.Pool.QueryRow(h.auditCtx(), `SELECT count(*) FROM audit_logs
		WHERE action='job.fail' AND resource_id=$1`, job.ID).Scan(&failed); err != nil {
		t.Fatalf("count job.fail: %v", err)
	}
	if failed != 1 {
		t.Fatalf("job.fail audit rows = %d, want 1", failed)
	}
}

// jobStatus is the decoded get-job body the harness polls.
type jobStatus struct {
	ID          string `json:"id"`
	Status      string `json:"status"`
	Progress    int    `json:"progress"`
	DownloadURL string `json:"download_url"`
}

// waitJob polls the job until it reaches a terminal state.
func (h *asyncHarness) waitJob(id string) jobStatus {
	h.t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	var last jobStatus
	for time.Now().Before(deadline) {
		res := h.do(http.MethodGet, "/v1/jobs/"+id, nil)
		if res.StatusCode == http.StatusTooManyRequests {
			res.Body.Close()
			time.Sleep(120 * time.Millisecond)
			continue
		}
		if res.StatusCode != http.StatusOK {
			h.t.Fatalf("get job %s = %d %s", id, res.StatusCode, h.read(res))
		}
		if err := json.Unmarshal(h.read(res), &last); err != nil {
			h.t.Fatalf("decode job: %v", err)
		}
		switch last.Status {
		case "succeeded", "failed", "cancelled", "expired":
			return last
		}
		time.Sleep(100 * time.Millisecond)
	}
	h.t.Fatalf("job %s did not finish: %+v", id, last)
	return last
}
