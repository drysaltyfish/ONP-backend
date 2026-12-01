package idempotency_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/httpx"
	"github.com/bitnp/onp-backend/internal/platform/idempotency"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/bitnp/onp-backend/internal/testutil"
	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// countingBody counts the bytes the code under test pulls out of a request
// body, so a test can assert how much of an oversized body ever reached
// memory. httptest.NewRequest leaves ContentLength at -1 for a reader it does
// not know, which is the chunked request of the P0 finding.
type countingBody struct {
	r io.Reader
	n int64
}

func (c *countingBody) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// mountOnly registers a route table so the idempotency layer can ask the
// route's body policy, without routing the test request through chi: the test
// drives the middleware directly and asserts what the middleware itself reads.
func mountOnly(routes httpx.Routes) {
	r := chi.NewRouter()
	r.Route(httpx.APIPrefix, func(v1 chi.Router) { routes.Mount(v1) })
}

func newMiddleware(store *idempotency.Store, handled *bool, status int) http.HandlerFunc {
	return idempotency.Middleware(store)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*handled = true
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, `{"ok":true}`)
	})).ServeHTTP
}

// TestOversizedChunkedBodyFailsBeforeItIsRead is the P0 regression: a write
// with an Idempotency-Key used to read the whole body before any route cap
// applied, so a chunked upload of any size reached memory. The middleware must
// answer 413 within the cap, never run the handler and never reserve the key.
func TestOversizedChunkedBodyFailsBeforeItIsRead(t *testing.T) {
	pool := testutil.Pool(t)
	store := idempotency.NewStore(pool)
	var handled bool
	h := newMiddleware(store, &handled, http.StatusCreated)

	body := &countingBody{r: strings.NewReader(strings.Repeat("a", 2<<20))}
	req := httptest.NewRequest(http.MethodPost, "/v1/apps", body)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", "oversized-1")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413: %s", rec.Code, rec.Body.String())
	}
	if handled {
		t.Fatal("the handler ran for a body over the route cap")
	}
	if limit := int64(1<<20) + 1; body.n > limit {
		t.Fatalf("the middleware read %d bytes of a 2 MiB body, want at most %d", body.n, limit)
	}
	if rows := countKeys(t, pool); rows != 0 {
		t.Fatalf("idempotency rows = %d, want 0: a rejected body must not reserve the key", rows)
	}
}

// TestIdempotencyBodyReadHonoursTheRouteCap keeps the cap a property of the
// route table: the same 3 KiB chunked body is refused on a 4 KiB-capped JSON
// route only when it actually exceeds that route's own cap.
func TestIdempotencyBodyReadHonoursTheRouteCap(t *testing.T) {
	pool := testutil.Pool(t)
	store := idempotency.NewStore(pool)
	var handled bool
	h := newMiddleware(store, &handled, http.StatusCreated)
	mountOnly(httpx.Routes{{Method: http.MethodPost, Path: "/capped", MaxBody: 4096, Handler: h}})

	body := &countingBody{r: strings.NewReader(strings.Repeat("b", 8192))}
	req := httptest.NewRequest(http.MethodPost, "/v1/capped", body)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", "capped-1")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413: %s", rec.Code, rec.Body.String())
	}
	if handled {
		t.Fatal("the handler ran for a body over the route cap")
	}
	if limit := int64(4096) + 1; body.n > limit {
		t.Fatalf("the middleware read %d bytes, want at most the route cap %d", body.n, limit)
	}
}

// TestMultipartBodyIsNotReadByTheIdempotencyLayer: an upload route keeps its
// streaming contract. The middleware must not buffer a 1 GiB-class body and
// must not turn an upload into a 413 of the JSON cap.
func TestMultipartBodyIsNotReadByTheIdempotencyLayer(t *testing.T) {
	pool := testutil.Pool(t)
	store := idempotency.NewStore(pool)
	var handled bool
	h := newMiddleware(store, &handled, http.StatusAccepted)
	mountOnly(httpx.Routes{{
		Method: http.MethodPost, Path: "/imports", Body: httpx.BodyMultipart,
		MaxBody: 1 << 30, Handler: h,
	}})

	body := &countingBody{r: strings.NewReader(strings.Repeat("c", 2<<20))}
	req := httptest.NewRequest(http.MethodPost, "/v1/imports", body)
	req.Header.Set("Content-Type", "multipart/form-data; boundary=x")
	req.Header.Set("Idempotency-Key", "upload-1")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusAccepted {
		t.Fatalf("multipart upload under its own cap = %d, want 202: %s", rec.Code, rec.Body.String())
	}
	if !handled {
		t.Fatal("the handler did not run for the upload")
	}
	if body.n != 0 {
		t.Fatalf("the middleware buffered %d bytes of a multipart upload, want 0", body.n)
	}
}

// TestCompleteInTxDoesNotMarkCompletedWithoutTheRow pins the visible half of
// the RowsAffected finding: an update that matched no reservation row must not
// claim the response was remembered, because a later retry would replay
// whatever the row's real owner stored.
func TestCompleteInTxDoesNotMarkCompletedWithoutTheRow(t *testing.T) {
	pool := testutil.Pool(t)
	ctx := context.Background()
	st := &reqctx.IdempotencyState{TenantID: "tenant-a", Key: "missing", Fingerprint: "fp"}
	ctx = reqctx.WithIdempotencyState(ctx, st)
	err := db.InTx(ctx, pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		return idempotency.CompleteInTx(ctx, tx, http.StatusCreated, []byte(`{}`))
	})
	if err != nil {
		t.Fatalf("complete: %v", err)
	}
	if st.Completed {
		t.Fatal("a completion that updated no row must not mark the request completed")
	}
}

func TestCompleteWithoutTheRowDoesNotMarkCompleted(t *testing.T) {
	pool := testutil.Pool(t)
	store := idempotency.NewStore(pool)
	st := &reqctx.IdempotencyState{TenantID: "tenant-a", Key: "missing", Fingerprint: "fp"}
	if err := store.Complete(context.Background(), st, http.StatusCreated, []byte(`{}`)); err != nil {
		t.Fatalf("complete: %v", err)
	}
	if st.Completed {
		t.Fatal("a completion that updated no row must not mark the request completed")
	}
}

func countKeys(t *testing.T, pool *pgxpool.Pool) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), "SELECT count(*) FROM idempotency_keys").Scan(&n); err != nil {
		t.Fatalf("count idempotency rows: %v", err)
	}
	return n
}
