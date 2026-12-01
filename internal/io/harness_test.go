package io_test

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/configsvc"
	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/identity"
	dataio "github.com/bitnp/onp-backend/internal/io"
	"github.com/bitnp/onp-backend/internal/platform/jobs"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/bitnp/onp-backend/internal/policy"
	"github.com/bitnp/onp-backend/internal/testutil"
)

// TestMain starts the embedded PostgreSQL the package shares.
func TestMain(m *testing.M) { testutil.Main(m) }

// offsetClock is the clock of an export test: it follows real time, so the
// token bucket of the rate limiter refills while the test polls, and it carries
// an offset so a retention test travels seven days into the future in one step.
type offsetClock struct {
	mu     sync.Mutex
	offset time.Duration
}

func (c *offsetClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return time.Now().UTC().Add(c.offset)
}

// Advance moves the clock forward for the rest of the test.
func (c *offsetClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.offset += d
}

// harness is the assembled application of one data-in/out test: a movable clock
// (the artifact retention is time based), an artifact directory of the test's
// own and the job worker pool started so a submitted export or import actually
// runs. The import half additionally carries the fixture table every import case
// writes into; the export half creates its own tables per case.
type harness struct {
	t      testing.TB
	stack  *testutil.Stack
	tenant *testutil.TenantRef
	clk    *offsetClock
	dir    string

	// The import fixture: a required text column, a number column, a free text
	// column and a checkbox. It is materialized on the first tableID call, so a
	// test that never imports pays nothing for it.
	table *testutil.TableRef
	name  *testutil.FieldRef
	qty   *testutil.FieldRef
	note  *testutil.FieldRef
	flag  *testutil.FieldRef
}

// testReporter is the subset of *testing.T and *testing.B the io harness needs.
// Both expose Setenv, which testing.TB does not, and the artifact root is
// published through the environment before the stack is built.
type testReporter interface {
	testing.TB
	Setenv(key, value string)
}

// newIOService is the one construction call of the io package tests: the cases
// that need a variant instance (a read scope that resolves a table to the
// table's own tenant, a job store that records the filters it is asked for)
// express a composition the complete testutil.Stack graph cannot.
// seam: io 变体实例：自定义 ReadScope 与记录 jobs 过滤条件，完整 Stack 表达不了
func newIOService(d dataio.Deps) *dataio.Service { return dataio.New(d) }

func newHarness(t testReporter) *harness {
	t.Helper()
	dir := t.TempDir()
	// app.Build resolves the artifact root from Deps and then ARTIFACT_DIR, so
	// the test publishes the environment value before the stack is built.
	t.Setenv("ARTIFACT_DIR", dir)
	clk := &offsetClock{}
	stack := testutil.NewStackWith(t, testutil.StackOptions{Clock: clk})
	ctx, cancel := context.WithCancel(context.Background())
	stack.Runtime.Jobs.Start(ctx)
	t.Cleanup(cancel)
	tenant := stack.Seed().Tenant()
	table := tenant.App().NewTable()
	return &harness{
		t: t, stack: stack, tenant: tenant, clk: clk, dir: dir,
		table: table,
		name:  table.Field(testutil.FieldSpec{Name: "名称", Type: fieldtype.Text, Required: true}),
		qty:   table.Field(testutil.FieldSpec{Name: "数量", Type: fieldtype.Number}),
		note:  table.Field(testutil.FieldSpec{Name: "备注", Type: fieldtype.Text}),
		flag:  table.Field(testutil.FieldSpec{Name: "已确认", Type: fieldtype.Checkbox}),
	}
}

// ctx is a service context of the seeded tenant administrator.
func (h *harness) ctx() context.Context {
	ctx := reqctx.WithTenantID(context.Background(), h.tenant.TenantID)
	return reqctx.WithUserID(ctx, h.tenant.UserID)
}

// fields returns the materialized fields of a table keyed by name.
func (h *harness) fields(tableID string) map[string]data.Field {
	h.t.Helper()
	listed, err := h.stack.Runtime.Data.ListFields(h.ctx(), tableID)
	if err != nil {
		h.t.Fatalf("list fields of table %s: %v", tableID, err)
	}
	out := make(map[string]data.Field, len(listed))
	for _, field := range listed {
		out[field.Name] = field
	}
	return out
}

// exportStatus is the decoded body of GET /v1/exports/{export_id}.
type exportStatus struct {
	ID          string `json:"id"`
	Format      string `json:"format"`
	Status      string `json:"status"`
	Progress    int    `json:"progress"`
	Phase       string `json:"phase"`
	Rows        int64  `json:"rows"`
	DownloadURL string `json:"download_url"`
	Error       *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// apiError is the canonical error envelope.
type apiError struct {
	Error struct {
		Code    string         `json:"code"`
		Message string         `json:"message"`
		Details map[string]any `json:"details"`
	} `json:"error"`
}

func (h *harness) do(method, path string, body any) *http.Response {
	h.t.Helper()
	return h.doAs(h.tenant.TenantID, h.tenant.UserID, method, path, body)
}

// doAs sends one request as an explicit principal.
func (h *harness) doAs(tenantID, userID, method, path string, body any) *http.Response {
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
	if tenantID != "" {
		req.Header.Set(testutil.HeaderTenant, tenantID+":"+userID)
	}
	res, err := h.stack.Client().Do(req)
	if err != nil {
		h.t.Fatalf("%s %s: %v", method, path, err)
	}
	return res
}

func readAll(t testing.TB, res *http.Response) []byte {
	t.Helper()
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return body
}

func decodeJSON(t testing.TB, res *http.Response, out any) {
	t.Helper()
	body := readAll(t, res)
	if err := json.Unmarshal(body, out); err != nil {
		t.Fatalf("decode json (%s): %v", body, err)
	}
}

func decodeError(t *testing.T, res *http.Response) apiError {
	t.Helper()
	body := readAll(t, res)
	var envelope apiError
	if err := json.Unmarshal(body, &envelope); err != nil {
		t.Fatalf("decode error (%s): %v", body, err)
	}
	return envelope
}

// submit creates one export job of the seeded table and returns the 202 body.
func (h *harness) submit(tableID string, body map[string]any) exportStatus {
	h.t.Helper()
	res := h.do(http.MethodPost, "/v1/tables/"+tableID+"/exports", body)
	if res.StatusCode != http.StatusAccepted {
		h.t.Fatalf("submit export = %d %s, want 202", res.StatusCode, readAll(h.t, res))
	}
	var job exportStatus
	decodeJSON(h.t, res, &job)
	if job.ID == "" {
		h.t.Fatal("submit export returned no job id")
	}
	return job
}

// wait polls the export status until it reaches a terminal state.
func (h *harness) wait(id string) exportStatus {
	h.t.Helper()
	deadline := time.Now().Add(waitBudget(60 * time.Second))
	var last exportStatus
	for time.Now().Before(deadline) {
		res := h.do(http.MethodGet, "/v1/exports/"+id, nil)
		if res.StatusCode == http.StatusTooManyRequests {
			// The stack rate-limits one user per second; polling is the test's
			// own traffic, so it backs off instead of failing.
			res.Body.Close()
			time.Sleep(120 * time.Millisecond)
			continue
		}
		if res.StatusCode != http.StatusOK {
			h.t.Fatalf("get export %s = %d %s", id, res.StatusCode, readAll(h.t, res))
		}
		var current exportStatus
		decodeJSON(h.t, res, &current)
		last = current
		switch current.Status {
		case "succeeded", "failed", "cancelled", "expired":
			return current
		}
		time.Sleep(100 * time.Millisecond)
	}
	h.t.Fatalf("export %s did not finish: status=%s progress=%d phase=%s", id, last.Status, last.Progress, last.Phase)
	return last
}

// download fetches an artifact by its download URL and returns the status and
// the body.
func (h *harness) download(url string) (int, []byte) {
	h.t.Helper()
	res := h.do(http.MethodGet, url, nil)
	return res.StatusCode, readAll(h.t, res)
}

// downloadCSV fetches the artifact of a finished export and parses it.
func (h *harness) downloadCSV(status exportStatus) [][]string {
	h.t.Helper()
	if status.DownloadURL == "" {
		h.t.Fatalf("export %s reported no download url: %+v", status.ID, status)
	}
	code, body := h.download(status.DownloadURL)
	if code != http.StatusOK {
		h.t.Fatalf("download %s = %d %s", status.DownloadURL, code, body)
	}
	parsed, err := csv.NewReader(bytes.NewReader(body)).ReadAll()
	if err != nil {
		h.t.Fatalf("parse csv: %v", err)
	}
	return parsed
}

// columnIndex maps a CSV header to its column position.
func columnIndex(t *testing.T, header []string, name string) int {
	t.Helper()
	for index, cell := range header {
		if cell == name {
			return index
		}
	}
	t.Fatalf("csv header %v has no column %q", header, name)
	return -1
}

// --- import half of the harness (ticket 14) ---

// tableID materializes the import fixture table and returns its id.
func (h *harness) tableID() string {
	h.t.Helper()
	return h.table.TableID()
}

// ctxAs is the service context of one explicit principal of the seeded tenant.
func (h *harness) ctxAs(userID string) context.Context {
	ctx := reqctx.WithTenantID(context.Background(), h.tenant.TenantID)
	return reqctx.WithUserID(ctx, userID)
}

// uploadRequest is one import upload under construction.
type uploadRequest struct {
	filename             string
	file                 string
	format               string
	mapping              map[string]string
	dryRun               bool
	ignoreUnknownHeaders bool
	// omitFormat lets a case prove the format form field really is optional.
	omitFormat bool
}

// post uploads one CSV file and returns the response.
func (h *harness) post(tableID, userID string, in uploadRequest) *http.Response {
	h.t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	name := in.filename
	if name == "" {
		name = "data.csv"
	}
	part, err := writer.CreateFormFile("file", name)
	if err != nil {
		h.t.Fatalf("create file part: %v", err)
	}
	if _, err := io.WriteString(part, in.file); err != nil {
		h.t.Fatalf("write file part: %v", err)
	}
	if !in.omitFormat {
		format := in.format
		if format == "" {
			format = "csv"
		}
		if err := writer.WriteField("format", format); err != nil {
			h.t.Fatalf("write format: %v", err)
		}
	}
	if in.mapping != nil {
		raw, err := json.Marshal(in.mapping)
		if err != nil {
			h.t.Fatalf("marshal mapping: %v", err)
		}
		if err := writer.WriteField("mapping", string(raw)); err != nil {
			h.t.Fatalf("write mapping: %v", err)
		}
	}
	if in.dryRun {
		if err := writer.WriteField("dry_run", "true"); err != nil {
			h.t.Fatalf("write dry_run: %v", err)
		}
	}
	if in.ignoreUnknownHeaders {
		if err := writer.WriteField("ignore_unknown_headers", "true"); err != nil {
			h.t.Fatalf("write ignore_unknown_headers: %v", err)
		}
	}
	if err := writer.Close(); err != nil {
		h.t.Fatalf("close multipart writer: %v", err)
	}
	req, err := http.NewRequest(http.MethodPost, h.stack.Server.URL+"/v1/tables/"+tableID+"/imports", &body)
	if err != nil {
		h.t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())
	h.auth(req, userID)
	res, err := h.stack.Client().Do(req)
	if err != nil {
		h.t.Fatalf("post import: %v", err)
	}
	return res
}

// auth attaches the test credential of one user.
func (h *harness) auth(req *http.Request, userID string) {
	req.Header.Set(testutil.HeaderTenant, h.tenant.TenantID+":"+userID)
}

// doAsUser sends one authenticated request as an explicit principal of the
// seeded tenant. The shared do/doAs pair always acts as the administrator.
func (h *harness) doAsUser(userID, method, path string, payload any) *http.Response {
	h.t.Helper()
	return h.doAs(h.tenant.TenantID, userID, method, path, payload)
}

// jobOf decodes a job from one accepted submission.
func jobOf(t testing.TB, res *http.Response) jobs.Job {
	t.Helper()
	if res.StatusCode != http.StatusAccepted {
		t.Fatalf("status = %d, want 202 (body %s)", res.StatusCode, readAll(t, res))
	}
	raw := readAll(t, res)
	var job jobs.Job
	if err := json.Unmarshal(raw, &job); err != nil {
		t.Fatalf("decode job: %v (body %s)", err, raw)
	}
	return job
}

// waitFor polls one job through the service until the predicate holds.
func (h *harness) waitFor(id, userID string, predicate func(jobs.Job) bool) jobs.Job {
	h.t.Helper()
	deadline := time.Now().Add(waitBudget(120 * time.Second))
	var last jobs.Job
	for time.Now().Before(deadline) {
		job, err := h.stack.Runtime.Jobs.Get(h.ctxAs(userID), id)
		if err != nil {
			h.t.Fatalf("get job %s: %v", id, err)
		}
		last = job
		if predicate(job) {
			return job
		}
		time.Sleep(20 * time.Millisecond)
	}
	h.t.Fatalf("job %s did not reach the expected state: status=%s phase=%s error=%v", id, last.Status, last.Phase, last.Error)
	return last
}

// waitStatus polls one job until it reaches a terminal status. A different
// terminal status fails immediately instead of waiting out the deadline.
func (h *harness) waitStatus(id, userID string, status jobs.Status) jobs.Job {
	h.t.Helper()
	return h.waitFor(id, userID, func(job jobs.Job) bool {
		if job.Status == status {
			return true
		}
		if job.Status.Terminal() {
			h.t.Fatalf("job %s reached %s, want %s (error %v, result %v)",
				id, job.Status, status, job.Error, job.Result)
		}
		return false
	})
}

// artifact fetches the first artifact of one job through its download URL.
func (h *harness) artifact(job jobs.Job, userID string) string {
	h.t.Helper()
	if job.DownloadURL == "" {
		h.t.Fatalf("job %s produced no artifact", job.ID)
	}
	res := h.doAsUser(userID, http.MethodGet, job.DownloadURL, nil)
	if res.StatusCode != http.StatusOK {
		h.t.Fatalf("download artifact: %d %s", res.StatusCode, readAll(h.t, res))
	}
	return string(readAll(h.t, res))
}

// anyRecordID returns one active record id of the import fixture table.
func (h *harness) anyRecordID() string {
	h.t.Helper()
	var id string
	if err := h.stack.Pool.QueryRow(context.Background(),
		"SELECT id FROM records WHERE table_id=$1 AND deleted_at IS NULL LIMIT 1",
		h.tableID()).Scan(&id); err != nil {
		h.t.Fatalf("load a record id: %v", err)
	}
	return id
}

// countRecords counts the active records of the import fixture table.
func (h *harness) countRecords() int {
	h.t.Helper()
	var total int
	if err := h.stack.Pool.QueryRow(context.Background(),
		"SELECT count(*) FROM records WHERE table_id=$1 AND deleted_at IS NULL", h.tableID()).Scan(&total); err != nil {
		h.t.Fatalf("count records: %v", err)
	}
	return total
}

// countOperations counts the operations log rows of the import fixture table.
func (h *harness) countOperations() int {
	h.t.Helper()
	var total int
	if err := h.stack.Pool.QueryRow(context.Background(),
		"SELECT count(*) FROM operations WHERE table_id=$1", h.tableID()).Scan(&total); err != nil {
		h.t.Fatalf("count operations: %v", err)
	}
	return total
}

// countStatus counts the operations of the import fixture table in one
// broadcast state.
func (h *harness) countStatus(status string) int {
	h.t.Helper()
	var total int
	if err := h.stack.Pool.QueryRow(context.Background(),
		"SELECT count(*) FROM operations WHERE table_id=$1 AND broadcast_status=$2",
		h.tableID(), status).Scan(&total); err != nil {
		h.t.Fatalf("count %s operations: %v", status, err)
	}
	return total
}

// tableSeq reads the current sequence of the import fixture table.
func (h *harness) tableSeq() int64 {
	h.t.Helper()
	var seq int64
	if err := h.stack.Pool.QueryRow(context.Background(),
		"SELECT seq FROM tables WHERE id=$1", h.tableID()).Scan(&seq); err != nil {
		h.t.Fatalf("read table seq: %v", err)
	}
	return seq
}

// countJobs counts the import jobs of the seeded tenant.
func (h *harness) countJobs() int {
	h.t.Helper()
	var total int
	if err := h.stack.Pool.QueryRow(context.Background(),
		"SELECT count(*) FROM jobs WHERE tenant_id=$1 AND type=$2",
		h.tenant.TenantID, string(jobs.KindImport)).Scan(&total); err != nil {
		h.t.Fatalf("count jobs: %v", err)
	}
	return total
}

// jobPage is the offset page the import list returns.
type jobPage struct {
	Items []jobs.Job `json:"items"`
	Total int        `json:"total"`
}

// listImports reads one page of the import list as the administrator.
func (h *harness) listImports(tableID, query string) jobPage {
	h.t.Helper()
	res := h.do(http.MethodGet, "/v1/tables/"+tableID+"/imports"+query, nil)
	if res.StatusCode != http.StatusOK {
		h.t.Fatalf("list imports: %d %s", res.StatusCode, readAll(h.t, res))
	}
	var page jobPage
	if err := json.Unmarshal(readAll(h.t, res), &page); err != nil {
		h.t.Fatalf("decode page: %v", err)
	}
	return page
}

// setLimit overrides one tenant limit through the configuration service, which
// is the same path an administrator uses.
func (h *harness) setLimit(key string, value int) {
	h.t.Helper()
	actor := configsvc.Actor{
		UserID: h.tenant.UserID, TenantID: h.tenant.TenantID,
		Scopes: []string{identity.ScopeTenantAdmin},
	}
	if _, err := h.stack.Runtime.Config.SetTenantLimits(context.Background(), actor, h.tenant.TenantID,
		map[string]int{key: value}); err != nil {
		h.t.Fatalf("set tenant limit %s: %v", key, err)
	}
}

// newUser inserts one active user of the seeded tenant. It is a fixture write,
// not a service call: the slice under test never creates users.
func (h *harness) newUser(username string) string {
	h.t.Helper()
	id := "usr-" + username + "-" + fmt.Sprint(time.Now().UnixNano())
	if _, err := h.stack.Pool.Exec(context.Background(),
		"INSERT INTO users (id, tenant_id, username, email, status, password_hash, scopes, auth_epoch, created_at, updated_at) "+
			"VALUES ($1,$2,$3,$4,'active','x','{}',0,now(),now())",
		id, h.tenant.TenantID, username, username+"-"+id+"@example.test"); err != nil {
		h.t.Fatalf("create user %s: %v", username, err)
	}
	return id
}

// grantRole creates one app role and binds it to a user on the import fixture
// table.
func (h *harness) grantRole(userID string, permissions map[string][]string, predicate, fieldPerms map[string]any) {
	h.t.Helper()
	ctx := h.ctxAs(h.tenant.UserID)
	in := policy.RoleInput{Name: "import-" + userID, Permissions: permissions}
	if predicate != nil {
		raw, err := json.Marshal(predicate)
		if err != nil {
			h.t.Fatalf("marshal predicate: %v", err)
		}
		in.RowPredicate = raw
	}
	if fieldPerms != nil {
		raw, err := json.Marshal(fieldPerms)
		if err != nil {
			h.t.Fatalf("marshal field permissions: %v", err)
		}
		in.FieldPerms = raw
	}
	appID := h.tenant.App().AppID
	role, err := h.stack.Runtime.Policy.CreateRole(ctx, appID, in)
	if err != nil {
		h.t.Fatalf("create role: %v", err)
	}
	if _, err := h.stack.Runtime.Policy.CreateBinding(ctx, appID, policy.RoleBinding{
		RoleID: role.ID, PrincipalType: policy.PrincipalUser, PrincipalID: userID,
		ResourceType: policy.BindTable, ResourceID: h.tableID(),
	}); err != nil {
		h.t.Fatalf("create binding: %v", err)
	}
}

// loginToken returns a real session token for one user, which the collaboration
// handshake needs (the test credential header is an HTTP-only seam).
func (h *harness) loginToken(userID string) string {
	h.t.Helper()
	var username string
	if err := h.stack.Pool.QueryRow(context.Background(),
		"SELECT username FROM users WHERE id=$1", userID).Scan(&username); err != nil {
		h.t.Fatalf("load username: %v", err)
	}
	payload, err := json.Marshal(map[string]string{"username": username, "password": testutil.DefaultPassword})
	if err != nil {
		h.t.Fatalf("marshal login: %v", err)
	}
	res, err := h.stack.Client().Post(h.stack.Server.URL+"/v1/auth/login", "application/json", bytes.NewReader(payload))
	if err != nil {
		h.t.Fatalf("login: %v", err)
	}
	if res.StatusCode != http.StatusOK {
		h.t.Fatalf("login: %d %s", res.StatusCode, readAll(h.t, res))
	}
	var pair struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(readAll(h.t, res), &pair); err != nil {
		h.t.Fatalf("decode login: %v", err)
	}
	if pair.AccessToken == "" {
		h.t.Fatalf("login returned no access token")
	}
	return pair.AccessToken
}

// csvOf renders a CSV document with a header row and the given data rows.
func csvOf(header string, rows ...string) string {
	lines := append([]string{header}, rows...)
	return strings.Join(lines, "\n") + "\n"
}

// numberedRows renders n two-column data rows of one file.
func numberedRows(n int, qty string) []string {
	rows := make([]string, 0, n)
	for i := 1; i <= n; i++ {
		rows = append(rows, fmt.Sprintf("name-%d,%s", i, qty))
	}
	return rows
}

// countGapAlerts counts the collaboration gap alerts recorded so far. The hub
// emits an unregistered source, so the audit sink stores it as unclassified and
// the summary is the stable thing to look for.
func (h *harness) countGapAlerts() int {
	h.t.Helper()
	var total int
	if err := h.stack.Pool.QueryRow(context.Background(),
		"SELECT count(*) FROM alerts WHERE summary LIKE $1",
		"%not delivered to subscribers%").Scan(&total); err != nil {
		h.t.Fatalf("count gap alerts: %v", err)
	}
	return total
}

// waitBudget sizes the window in which one background job — a 50k-row import or
// export — has to reach a terminal state.
//
// Same rule as internal/collab's waitBudget: the default gate runs up to
// GOMAXPROCS test binaries, each starting its own PostgreSQL, so the wall clock
// a volume job needs is set by that load. The fixed 60s/120s deadlines this
// replaces were measured on an idle box. Capped at 15m so a genuine hang still
// fails inside the gate's -timeout 30m. ONP_COLLAB_WAIT_TIMEOUT overrides it.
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
	scaled := base * time.Duration(concurrency)
	if scaled > 15*time.Minute {
		return 15 * time.Minute
	}
	return scaled
}
