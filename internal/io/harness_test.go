package io_test

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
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

// harness is the assembled application of one export test: a movable clock (the
// artifact retention is time based), an artifact directory of the test's own
// and the job worker pool started so a submitted export actually runs.
type harness struct {
	t      *testing.T
	stack  *testutil.Stack
	tenant *testutil.TenantRef
	clk    *offsetClock
	dir    string
}

func newHarness(t *testing.T) *harness {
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
	return &harness{t: t, stack: stack, tenant: stack.Seed().Tenant(), clk: clk, dir: dir}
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

func readAll(t *testing.T, res *http.Response) []byte {
	t.Helper()
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return body
}

func decodeJSON(t *testing.T, res *http.Response, out any) {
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
	deadline := time.Now().Add(60 * time.Second)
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
