package idempotency_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/idempotency"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/bitnp/onp-backend/internal/testutil"
	"github.com/jackc/pgx/v5"
)

func TestMain(m *testing.M) { testutil.Main(m) }

func TestReplayAndReuse(t *testing.T) {
	pool := testutil.Pool(t)
	store := idempotency.NewStore(pool)
	var calls atomic.Int32
	h := idempotency.Middleware(store)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	ts := httptest.NewServer(h)
	defer ts.Close()

	do := func(body string) *http.Response {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/apps", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", "key-1")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	res := do(`{"name":"a"}`)
	body, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if res.StatusCode != http.StatusCreated || !strings.Contains(string(body), "ok") {
		t.Fatalf("first: %d %s", res.StatusCode, body)
	}
	res = do(`{"name":"a"}`)
	body, _ = io.ReadAll(res.Body)
	_ = res.Body.Close()
	if res.StatusCode != http.StatusCreated || res.Header.Get("Idempotent-Replayed") != "true" {
		t.Fatalf("replay: %d %s", res.StatusCode, body)
	}
	if calls.Load() != 1 {
		t.Fatalf("handler called %d times", calls.Load())
	}
	res = do(`{"name":"b"}`)
	_ = res.Body.Close()
	if res.StatusCode != http.StatusConflict {
		t.Fatalf("reuse: %d", res.StatusCode)
	}
}

// TestCompleteJSONInTxStoresTheSnapshot pins the shared create-response
// helper: the payload is JSON encoded inside the caller's transaction and a
// later retry replays it byte for byte.
func TestCompleteJSONInTxStoresTheSnapshot(t *testing.T) {
	pool := testutil.Pool(t)
	store := idempotency.NewStore(pool)
	ctx := context.Background()
	if _, outcome, err := store.Begin(ctx, "tenant-a", "key-1", http.MethodPost, "/v1/apps", "fp"); err != nil || outcome != idempotency.Proceed {
		t.Fatalf("begin = %v, %v", outcome, err)
	}
	st := &reqctx.IdempotencyState{TenantID: "tenant-a", Key: "key-1", Fingerprint: "fp"}
	ctx = reqctx.WithIdempotencyState(ctx, st)
	err := db.InTx(ctx, pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		return idempotency.CompleteJSONInTx(ctx, tx, http.StatusCreated, map[string]any{"id": "app-1"})
	})
	if err != nil {
		t.Fatalf("complete: %v", err)
	}
	if !st.Completed {
		t.Fatal("complete must mark the request state completed")
	}

	rec, outcome, err := store.Begin(ctx, "tenant-a", "key-1", http.MethodPost, "/v1/apps", "fp")
	if err != nil {
		t.Fatalf("replay begin: %v", err)
	}
	if outcome != idempotency.Replay || rec.Status != http.StatusCreated {
		t.Fatalf("outcome = %v, status = %d, want replay/201", outcome, rec.Status)
	}
	if string(rec.Body) != `{"id":"app-1"}` {
		t.Fatalf("body = %s", rec.Body)
	}
}

// TestCompleteJSONInTxWithoutStateIsANoOp: a request that did not present an
// idempotency key must not touch the table or the transaction.
func TestCompleteJSONInTxWithoutStateIsANoOp(t *testing.T) {
	if err := idempotency.CompleteJSONInTx(context.Background(), nil, http.StatusCreated, map[string]any{"id": "x"}); err != nil {
		t.Fatalf("no-op: %v", err)
	}
}

// TestCompleteJSONInTxMapsMarshalFailure keeps an unencodable payload an
// internal error, exactly like the three per-service copies it replaced.
func TestCompleteJSONInTxMapsMarshalFailure(t *testing.T) {
	st := &reqctx.IdempotencyState{TenantID: "tenant-a", Key: "key-1"}
	ctx := reqctx.WithIdempotencyState(context.Background(), st)
	err := idempotency.CompleteJSONInTx(ctx, nil, http.StatusCreated, make(chan int))
	typed, ok := errs.As(err)
	if !ok || typed.Code != "internal.error" {
		t.Fatalf("error = %v, want internal.error", err)
	}
	if st.Completed {
		t.Fatal("a failed encode must not mark the request completed")
	}
}

var _ = slog.New
