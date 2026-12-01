package io_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/io"
	"github.com/bitnp/onp-backend/internal/platform/httpx"
	"github.com/bitnp/onp-backend/internal/platform/jobs"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/bitnp/onp-backend/internal/policy"
	"github.com/bitnp/onp-backend/internal/records"
	"github.com/go-chi/chi/v5"
)

// tableTenant is the tenant the resolved read scope reports: the table's own,
// which is what records.ReadScope returns once the caller may read the table.
const tableTenant = "tenant-of-table"

// scopeReader resolves every table to tableTenant. The caller's own tenant is
// deliberately different in the test below: it models a caller whose active
// tenant is not the table's (a platform administrator carries no tenant at
// all, so its tenant-scoped job query would match nothing).
type scopeReader struct{}

func (scopeReader) ReadScope(_ context.Context, tableID string) (records.ReadScope, error) {
	return records.ReadScope{
		Table: data.Table{ID: tableID, TenantID: tableTenant},
		Sub:   policy.Subject{TenantID: tableTenant, UserID: "reader"},
	}, nil
}

// jobStore keeps the task of tableTenant and applies the filter the way the
// jobs table does: a filter that names another tenant matches nothing.
type jobStore struct {
	listed []jobs.Filter
}

func (s *jobStore) Submit(context.Context, jobs.SubmitInput) (jobs.Job, error) {
	return jobs.Job{}, nil
}

func (s *jobStore) Get(context.Context, string) (jobs.Job, error) {
	return jobs.Job{}, nil
}

func (s *jobStore) List(_ context.Context, filter jobs.Filter) ([]jobs.Job, int, error) {
	s.listed = append(s.listed, filter)
	if filter.TenantID != tableTenant {
		return nil, 0, nil
	}
	return []jobs.Job{{
		ID: "job-1", TenantID: tableTenant, Type: filter.Kind, Status: jobs.StatusSucceeded,
		Params: map[string]any{"table_id": "tbl-1"},
	}}, 1, nil
}

func (s *jobStore) Register(jobs.Kind, jobs.Handler) {}

func (s *jobStore) GuardRetry(jobs.Kind, jobs.RetryGuard) {}

// TestTaskListsUseTheTableTenantNotTheCallerTenant pins the tenant口径 of the
// two task lists (ticket 20, item 2): both resolve the read scope of the table
// and page that scope's tenant. The caller's active tenant is not the source —
// a platform administrator has none, and a list keyed on it silently answered
// 200 with items: [] for a table the caller could read.
func TestTaskListsUseTheTableTenantNotTheCallerTenant(t *testing.T) {
	store := &jobStore{}
	// The variant composition lives in the one assembly point of the package,
	// newIOService: the read scope and the job store are the seams this case owns.
	svc := newIOService(io.Deps{Records: scopeReader{}, Jobs: store, Registry: fieldtype.M1()})
	router := chi.NewRouter()
	router.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// A platform administrator: the scope, no active tenant.
			ctx := reqctx.WithTenantID(r.Context(), "")
			ctx = reqctx.WithUserID(ctx, "platform-admin")
			ctx = reqctx.WithScopes(ctx, []string{"platform_admin"})
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	})
	httpx.Mount(router, svc.Routes())
	server := httptest.NewServer(router)
	defer server.Close()

	for _, path := range []string{"/tables/tbl-1/exports", "/tables/tbl-1/imports"} {
		res, err := http.Get(server.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		body := readAll(t, res)
		if res.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = %d %s, want 200", path, res.StatusCode, body)
		}
		var page taskPage
		if err := json.Unmarshal(body, &page); err != nil {
			t.Fatalf("decode %s body %s: %v", path, body, err)
		}
		if page.Total != 1 || len(page.Items) != 1 {
			t.Fatalf("GET %s = total %d items %d, want the table tenant's one task (body %s)",
				path, page.Total, len(page.Items), body)
		}
	}
	if len(store.listed) != 2 {
		t.Fatalf("job store listed %d times, want 2", len(store.listed))
	}
	for _, filter := range store.listed {
		if filter.TenantID != tableTenant {
			t.Fatalf("jobs.List tenant = %q, want the resolved scope tenant %q", filter.TenantID, tableTenant)
		}
	}
}
