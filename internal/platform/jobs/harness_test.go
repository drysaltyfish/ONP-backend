package jobs_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/clock"
	"github.com/bitnp/onp-backend/internal/platform/jobs"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/bitnp/onp-backend/internal/testutil"
)

// TestMain starts the embedded PostgreSQL the package shares.
func TestMain(m *testing.M) { testutil.Main(m) }

// harness is the assembled application of one test plus the pieces the job
// framework needs: a frozen clock (leases and retention are time-based), an
// artifact directory of the test's own, and one seeded tenant.
type harness struct {
	t      *testing.T
	stack  *testutil.Stack
	tenant *testutil.TenantRef
	clk    *clock.Fixed
	svc    *jobs.Service
	dir    string
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	dir := t.TempDir()
	// app.Build resolves the artifact root from Deps, then ARTIFACT_DIR, so the
	// test only has to publish the environment value before the stack is built.
	t.Setenv("ARTIFACT_DIR", dir)
	clk := &clock.Fixed{T: time.Now().UTC().Truncate(time.Second)}
	stack := testutil.NewStackWith(t, testutil.StackOptions{Clock: clk})
	return &harness{t: t, stack: stack, tenant: stack.Seed().Tenant(), clk: clk, svc: stack.Runtime.Jobs, dir: dir}
}

// bareService assembles a second jobs framework on the same database that
// registered no handler at all. Two rules need it: an unregistered type must
// fail instead of waiting in the queue, and a cancel from a worker that owns no
// attempt is a conflict. Both are assertions about the framework itself, not
// about a slice, so the assembled application cannot provide the instance.
func (h *harness) bareService() *jobs.Service {
	// seam: 任务基座测试豁免（spec D13/R5）：装配会为每个任务类型注册 handler，断言「未注册类型必须失败」需要一个没有 handler 的框架实例。
	return jobs.New(jobs.Deps{Pool: h.stack.Pool, Clock: h.clk, Audit: h.stack.Runtime.Audit, Dir: h.dir})
}

// ctx is a request-shaped context of the seeded tenant: the job services read
// the tenant and the actor from it exactly like an HTTP handler does.
func (h *harness) ctx() context.Context {
	ctx := reqctx.WithTenantID(context.Background(), h.tenant.TenantID)
	return reqctx.WithUserID(ctx, h.tenant.UserID)
}

// start launches the worker pool for the rest of the test.
func (h *harness) start() {
	h.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	h.svc.Start(ctx)
	h.t.Cleanup(cancel)
}

// submit queues one job of the seeded tenant.
func (h *harness) submit(in jobs.SubmitInput) jobs.Job {
	h.t.Helper()
	job, err := h.svc.Submit(h.ctx(), in)
	if err != nil {
		h.t.Fatalf("submit %s: %v", in.Type, err)
	}
	return job
}

// waitFor polls the job through the service until predicate holds.
func (h *harness) waitFor(id string, predicate func(jobs.Job) bool) jobs.Job {
	h.t.Helper()
	deadline := time.Now().Add(waitBudget(15 * time.Second))
	var last jobs.Job
	for time.Now().Before(deadline) {
		job, err := h.svc.Get(h.ctx(), id)
		if err != nil {
			h.t.Fatalf("get job %s: %v", id, err)
		}
		last = job
		if predicate(job) {
			return job
		}
		time.Sleep(20 * time.Millisecond)
	}
	h.t.Fatalf("job %s did not reach the expected state: status=%s attempt=%d phase=%s", id, last.Status, last.Attempt, last.Phase)
	return last
}

func (h *harness) waitStatus(id string, status jobs.Status) jobs.Job {
	h.t.Helper()
	return h.waitFor(id, func(job jobs.Job) bool { return job.Status == status })
}

// do sends one request authenticated as the seeded tenant.
func (h *harness) do(method, path string) *http.Response {
	h.t.Helper()
	return h.doAs(h.tenant.TenantID, h.tenant.UserID, method, path)
}

// doAs sends one request as an explicit principal; an empty tenant sends no
// credential at all.
func (h *harness) doAs(tenantID, userID, method, path string) *http.Response {
	h.t.Helper()
	req, err := http.NewRequest(method, h.stack.Server.URL+path, nil)
	if err != nil {
		h.t.Fatalf("build request: %v", err)
	}
	if tenantID != "" {
		req.Header.Set(testutil.HeaderTenant, tenantID+":"+userID)
	}
	res, err := h.stack.Client().Do(req)
	if err != nil {
		h.t.Fatalf("%s %s: %v", method, path, err)
	}
	return res
}

func readAll(t *testing.T, res *http.Response) []byte {
	t.Helper()
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return body
}

// apiError is the canonical error envelope.
type apiError struct {
	Error struct {
		Code    string         `json:"code"`
		Message string         `json:"message"`
		Details map[string]any `json:"details"`
	} `json:"error"`
}

func decodeError(t *testing.T, res *http.Response) apiError {
	t.Helper()
	body := readAll(t, res)
	var envelope apiError
	if err := json.Unmarshal(body, &envelope); err != nil {
		t.Fatalf("decode error envelope %q: %v", body, err)
	}
	return envelope
}

// jobPayload is the documented Job shape of the REST contract, decoded
// independently of the Go struct so a renamed or dropped member fails the
// test instead of following the implementation.
type jobPayload struct {
	ID          string `json:"id"`
	Type        string `json:"type"`
	Status      string `json:"status"`
	Progress    int    `json:"progress"`
	Phase       string `json:"phase"`
	Attempt     int    `json:"attempt"`
	MaxAttempts int    `json:"max_attempts"`
	Error       *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
	Result      map[string]any `json:"result"`
	CreatedAt   time.Time      `json:"created_at"`
	StartedAt   *time.Time     `json:"started_at"`
	FinishedAt  *time.Time     `json:"finished_at"`
	ExpiresAt   time.Time      `json:"expires_at"`
	DownloadURL string         `json:"download_url"`
}

func decodeJob(t *testing.T, res *http.Response) jobPayload {
	t.Helper()
	body := readAll(t, res)
	var payload jobPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("decode job %q: %v", body, err)
	}
	return payload
}

// auditActions returns the audit actions recorded for one resource.
func (h *harness) auditActions(resourceID string) []string {
	h.t.Helper()
	rows, err := h.stack.Pool.Query(context.Background(),
		`SELECT action FROM audit_logs WHERE resource_id=$1 ORDER BY created_at, id`, resourceID)
	if err != nil {
		h.t.Fatalf("query audit: %v", err)
	}
	defer rows.Close()
	var actions []string
	for rows.Next() {
		var action string
		if err := rows.Scan(&action); err != nil {
			h.t.Fatalf("scan audit action: %v", err)
		}
		actions = append(actions, action)
	}
	if err := rows.Err(); err != nil {
		h.t.Fatalf("audit rows: %v", err)
	}
	return actions
}

// artifactRecord is the stored metadata of one artifact, read straight from
// the table because the storage path is deliberately not part of the API.
type artifactRecord struct {
	ID             string
	JobID          string
	Filename       string
	ContentType    string
	ByteSize       int64
	ChecksumSHA256 string
	StoragePath    string
	ExpiresAt      time.Time
	Deleted        bool
}

func (h *harness) artifact(id string) artifactRecord {
	h.t.Helper()
	var record artifactRecord
	err := h.stack.Pool.QueryRow(context.Background(),
		`SELECT id, job_id, filename, content_type, byte_size, checksum_sha256, storage_path, expires_at, deleted_at IS NOT NULL
		 FROM job_artifacts WHERE id=$1`, id).
		Scan(&record.ID, &record.JobID, &record.Filename, &record.ContentType, &record.ByteSize,
			&record.ChecksumSHA256, &record.StoragePath, &record.ExpiresAt, &record.Deleted)
	if err != nil {
		h.t.Fatalf("load artifact %s: %v", id, err)
	}
	return record
}

// artifactRows counts the stored rows of one artifact id. A missing row is a
// count of zero, not a test failure, because "the row is gone" is the fact some
// cases assert.
func (h *harness) artifactRows(id string) int {
	h.t.Helper()
	var total int
	if err := h.stack.Pool.QueryRow(context.Background(),
		`SELECT count(*) FROM job_artifacts WHERE id=$1`, id).Scan(&total); err != nil {
		h.t.Fatalf("count artifact %s: %v", id, err)
	}
	return total
}

// fileExists reports whether a path exists.
func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// waitBudget sizes the window in which one job has to reach the state a test
// asserts. Same rule as internal/collab's waitBudget: the default gate runs up
// to GOMAXPROCS test binaries, each with its own PostgreSQL, so the wall clock
// a job needs is set by that load. Test files cannot be imported across
// packages, so the rule is spelled again here.
// ONP_COLLAB_WAIT_TIMEOUT overrides it for a slower machine or a hand-picked -p.
func waitBudget(base time.Duration) time.Duration {
	if raw := os.Getenv("ONP_COLLAB_WAIT_TIMEOUT"); raw != "" {
		parsed, err := time.ParseDuration(raw)
		if err != nil || parsed <= 0 {
			panic("ONP_COLLAB_WAIT_TIMEOUT must be a positive duration, got " + raw)
		}
		return parsed
	}
	concurrency := runtime.GOMAXPROCS(0)
	if concurrency < 1 {
		concurrency = 1
	}
	return base * time.Duration(concurrency)
}
