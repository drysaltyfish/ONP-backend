package idempotency_test

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bitnp/onp-backend/internal/platform/idempotency"
	"github.com/bitnp/onp-backend/internal/testutil"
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

var _ = slog.New
