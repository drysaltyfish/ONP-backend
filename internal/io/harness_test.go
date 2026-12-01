package io_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	stdio "io"
	"mime/multipart"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/configsvc"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/identity"
	"github.com/bitnp/onp-backend/internal/platform/jobs"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/bitnp/onp-backend/internal/policy"
	"github.com/bitnp/onp-backend/internal/testutil"
)

// TestMain starts the embedded PostgreSQL the package shares.
func TestMain(m *testing.M) { testutil.Main(m) }

// harness is the assembled application of one test plus the seeded table every
// import case imports into: a required text column, a number column and a free
// text column.
type harness struct {
	t      *testing.T
	stack  *testutil.Stack
	tenant *testutil.TenantRef
	table  *testutil.TableRef
	name   *testutil.FieldRef
	qty    *testutil.FieldRef
	note   *testutil.FieldRef
	flag   *testutil.FieldRef
	dir    string
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	dir := t.TempDir()
	// app.Build resolves the artifact root from Deps, then ARTIFACT_DIR.
	t.Setenv("ARTIFACT_DIR", dir)
	stack := testutil.NewStack(t)
	// The composition root starts the worker pool in production; the test stack
	// leaves that to the test so a job is never claimed before it is asserted on.
	ctx, cancel := context.WithCancel(context.Background())
	stack.Runtime.Jobs.Start(ctx)
	t.Cleanup(cancel)
	tenant := stack.Seed().Tenant()
	table := tenant.App().NewTable()
	h := &harness{
		t: t, stack: stack, tenant: tenant, table: table, dir: dir,
		name: table.Field(testutil.FieldSpec{Name: "名称", Type: fieldtype.Text, Required: true}),
		qty:  table.Field(testutil.FieldSpec{Name: "数量", Type: fieldtype.Number}),
		note: table.Field(testutil.FieldSpec{Name: "备注", Type: fieldtype.Text}),
		flag: table.Field(testutil.FieldSpec{Name: "已确认", Type: fieldtype.Checkbox}),
	}
	return h
}

// tableID materializes the table and returns its id.
func (h *harness) tableID() string {
	h.t.Helper()
	return h.table.TableID()
}

// ctx is the service context of one seeded or ad-hoc principal.
func (h *harness) ctx(userID string) context.Context {
	ctx := reqctx.WithTenantID(context.Background(), h.tenant.TenantID)
	return reqctx.WithUserID(ctx, userID)
}

// request is one upload request under construction.
type uploadRequest struct {
	filename             string
	file                 string
	format               string
	mapping              map[string]string
	dryRun               bool
	ignoreUnknownHeaders bool
	// omit lets a case prove a form field really is optional.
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
	if _, err := stdio.WriteString(part, in.file); err != nil {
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

// do sends one authenticated JSON request.
func (h *harness) do(method, path, userID string, payload any) *http.Response {
	h.t.Helper()
	var body stdio.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			h.t.Fatalf("marshal payload: %v", err)
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, h.stack.Server.URL+path, body)
	if err != nil {
		h.t.Fatalf("build request: %v", err)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	h.auth(req, userID)
	res, err := h.stack.Client().Do(req)
	if err != nil {
		h.t.Fatalf("%s %s: %v", method, path, err)
	}
	return res
}

// readAll consumes one response body.
func readAll(t *testing.T, res *http.Response) []byte {
	t.Helper()
	defer res.Body.Close()
	raw, err := stdio.ReadAll(res.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return raw
}

// apiError is the canonical error envelope.
type apiError struct {
	Error struct {
		Code    string         `json:"code"`
		Message string         `json:"message"`
		Details map[string]any `json:"details"`
	} `json:"error"`
}

// decodeError reads one error response.
func decodeError(t *testing.T, res *http.Response) apiError {
	t.Helper()
	raw := readAll(t, res)
	var envelope apiError
	if err := json.Unmarshal(raw, &envelope); err != nil {
		t.Fatalf("decode error envelope: %v (body %s)", err, raw)
	}
	return envelope
}

// jobOf decodes a job from one response.
func jobOf(t *testing.T, res *http.Response) jobs.Job {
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

// waitFor polls one job through the API until the predicate holds.
func (h *harness) waitFor(id, userID string, predicate func(jobs.Job) bool) jobs.Job {
	h.t.Helper()
	deadline := time.Now().Add(120 * time.Second)
	var last jobs.Job
	for time.Now().Before(deadline) {
		job, err := h.stack.Runtime.Jobs.Get(h.ctx(userID), id)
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
	res := h.do(http.MethodGet, job.DownloadURL, userID, nil)
	if res.StatusCode != http.StatusOK {
		h.t.Fatalf("download artifact: %d %s", res.StatusCode, readAll(h.t, res))
	}
	return string(readAll(h.t, res))
}

// anyRecordID returns one active record id of the seeded table.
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

// countStatus counts the operations of the seeded table in one broadcast state.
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

// listImports reads one page of the import list.
func (h *harness) listImports(tableID, query string) jobPage {
	h.t.Helper()
	res := h.do(http.MethodGet, "/v1/tables/"+tableID+"/imports"+query, h.tenant.UserID, nil)
	if res.StatusCode != http.StatusOK {
		h.t.Fatalf("list imports: %d %s", res.StatusCode, readAll(h.t, res))
	}
	var page jobPage
	if err := json.Unmarshal(readAll(h.t, res), &page); err != nil {
		h.t.Fatalf("decode page: %v", err)
	}
	return page
}

// countRecords counts the active records of the seeded table.
func (h *harness) countRecords() int {
	h.t.Helper()
	var total int
	if err := h.stack.Pool.QueryRow(context.Background(),
		"SELECT count(*) FROM records WHERE table_id=$1 AND deleted_at IS NULL", h.tableID()).Scan(&total); err != nil {
		h.t.Fatalf("count records: %v", err)
	}
	return total
}

// countOperations counts the operations log rows of the seeded table.
func (h *harness) countOperations() int {
	h.t.Helper()
	var total int
	if err := h.stack.Pool.QueryRow(context.Background(),
		"SELECT count(*) FROM operations WHERE table_id=$1", h.tableID()).Scan(&total); err != nil {
		h.t.Fatalf("count operations: %v", err)
	}
	return total
}

// tableSeq reads the current table sequence.
func (h *harness) tableSeq() int64 {
	h.t.Helper()
	var seq int64
	if err := h.stack.Pool.QueryRow(context.Background(),
		"SELECT seq FROM tables WHERE id=$1", h.tableID()).Scan(&seq); err != nil {
		h.t.Fatalf("read table seq: %v", err)
	}
	return seq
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

// grantRole creates one app role and binds it to a user on the seeded table.
func (h *harness) grantRole(userID string, permissions map[string][]string, predicate, fieldPerms map[string]any) {
	h.t.Helper()
	ctx := h.ctx(h.tenant.UserID)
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

// numberedRows renders n data rows of one two-column file.
func numberedRows(n int, qty string) []string {
	rows := make([]string, 0, n)
	for i := 1; i <= n; i++ {
		rows = append(rows, fmt.Sprintf("name-%d,%s", i, qty))
	}
	return rows
}
