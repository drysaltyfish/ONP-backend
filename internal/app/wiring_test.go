package app_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/audit"
	"github.com/bitnp/onp-backend/internal/configsvc"
	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/identity"
	"github.com/bitnp/onp-backend/internal/platform/config"
	"github.com/bitnp/onp-backend/internal/platform/events"
	"github.com/bitnp/onp-backend/internal/platform/server"
	"github.com/bitnp/onp-backend/internal/policy"
	"github.com/bitnp/onp-backend/internal/query"
	"github.com/bitnp/onp-backend/internal/records"
	"github.com/bitnp/onp-backend/internal/testutil"
	"github.com/bitnp/onp-backend/internal/views"
	"github.com/go-chi/chi/v5"
)

func TestMain(m *testing.M) { testutil.Main(m) }

type limitsAdapter struct{ svc *configsvc.Service }

func (a limitsAdapter) SetTenantLimits(ctx context.Context, actor identity.Actor, tenantID string, limits map[string]int) error {
	_, err := a.svc.SetTenantLimits(ctx, configsvc.Actor{UserID: actor.UserID, TenantID: actor.TenantID, Scopes: actor.Scopes}, tenantID, limits)
	return err
}

func TestAuthTenantWiring(t *testing.T) {
	pool := testutil.Pool(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	auditSvc := audit.New(audit.Deps{Pool: pool, Log: log, Retention: audit.StaticRetention(180)})
	auditSvc.Start(ctx)
	defer auditSvc.Close()
	cfgSvc := configsvc.New(configsvc.Deps{Pool: pool, Audit: auditSvc, Log: log})
	cfgSvc.Start(ctx)
	defer cfgSvc.Close()
	signer, err := identity.NewSigner([]byte("01234567890123456789012345678901"))
	if err != nil {
		t.Fatal(err)
	}
	checkers := data.NewCheckers(pool)
	pol := policy.New(policy.Deps{Pool: pool, Audit: auditSvc, Log: log, CacheTTL: 5 * time.Second, Fields: checkers, Resources: checkers})
	dataSvc := data.New(data.Deps{Pool: pool, Audit: auditSvc, Log: log, Policy: pol, Config: cfgSvc})
	recordsSvc := records.New(records.Deps{Pool: pool, Audit: auditSvc, Alert: auditSvc, Log: log, Policy: pol, Config: cfgSvc, Tables: dataSvc})
	querySvc, err := query.New(query.Deps{
		Pool: pool, Log: log, Config: cfgSvc.Limits(), Records: recordsSvc,
		CursorSecret: []byte("01234567890123456789012345678901"),
	})
	if err != nil {
		t.Fatal(err)
	}
	viewsSvc := views.New(views.Deps{Pool: pool, Audit: auditSvc, Log: log, Policy: pol, Config: cfgSvc, Records: querySvc})
	dataSvc.SetHooks(viewsSvc.Hooks())
	ident := identity.New(identity.Deps{Pool: pool, Signer: signer, Audit: auditSvc, Log: log, Apps: dataSvc, Limits: limitsAdapter{svc: cfgSvc}})
	bus := events.NewBus(pool, log)
	bus.Subscribe(identity.EventAuthChanged, ident.OnEvent)
	bus.Subscribe(identity.EventAuthzChanged, ident.OnEvent)
	bus.Subscribe(policy.EventAuthChanged, pol.OnEvent)
	bus.Subscribe(policy.EventAuthzChanged, pol.OnEvent)
	bus.Subscribe(configsvc.EventConfigChanged, cfgSvc.OnEvent)
	bus.Start(ctx)
	defer bus.Close()
	if _, err := ident.Bootstrap(ctx, "admin", "admin@example.com", "password-12345"); err != nil {
		t.Fatal(err)
	}
	mount := func(v1 chi.Router) {
		ident.Mount(v1)
		pol.Mount(v1)
		dataSvc.Mount(v1)
		recordsSvc.Mount(v1)
		querySvc.Mount(v1)
		viewsSvc.Mount(v1)
		cfgSvc.Mount(v1)
		auditSvc.Mount(v1)
	}
	srv := server.New(server.Deps{
		Config: config.Config{RequestTimeout: 10 * time.Second, MaxBodyBytes: 1 << 20}, Log: log, Pool: pool,
		Authenticator: ident.Authenticator(), PublicPaths: ident.PublicPaths(), Mount: mount,
		ExtraMiddleware: []func(http.Handler) http.Handler{cfgSvc.RateLimit()},
	})
	ts := httptest.NewServer(srv.Handler)
	defer ts.Close()

	login := func(user, pass string) (int, string) {
		body, _ := json.Marshal(map[string]string{"username": user, "password": pass})
		res, err := http.Post(ts.URL+"/v1/auth/login", "application/json", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var out struct {
			AccessToken string `json:"access_token"`
		}
		_ = json.NewDecoder(res.Body).Decode(&out)
		return res.StatusCode, out.AccessToken
	}
	code, token := login("admin", "password-12345")
	if code != 200 || token == "" {
		t.Fatalf("admin login: %d %q", code, token)
	}
	reqBody := `{"name":"acme","admin_username":"owner","admin_password":"password-12345","admin_email":"owner@example.com"}`
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/tenants", bytes.NewReader([]byte(reqBody)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if res.StatusCode != http.StatusCreated {
		t.Fatalf("create tenant: %d %s", res.StatusCode, body)
	}
	var createdTenant struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(body, &createdTenant); err != nil || createdTenant.ID == "" {
		t.Fatalf("decode tenant: %v %s", err, body)
	}
	// Tenant limit overrides are mapped onto the config slice.
	var patched struct {
		ID string `json:"id"`
	}
	doJSON(t, http.MethodPatch, ts.URL+"/v1/tenants/"+createdTenant.ID, token, `{"limits":{"limit.table_count":5}}`, http.StatusOK, &patched)
	req, _ = http.NewRequest(http.MethodGet, ts.URL+"/v1/admin/limits?tenant_id="+createdTenant.ID, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	res, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	limitBody, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if res.StatusCode != http.StatusOK || !bytes.Contains(limitBody, []byte("limit.table_count")) || !bytes.Contains(limitBody, []byte(":5")) {
		t.Fatalf("tenant limits: %d %s", res.StatusCode, limitBody)
	}
	code, ownerToken := login("owner", "password-12345")
	if code != 200 || ownerToken == "" {
		t.Fatalf("owner login: %d", code)
	}
	req, _ = http.NewRequest(http.MethodGet, ts.URL+"/v1/auth/me", nil)
	req.Header.Set("Authorization", "Bearer "+ownerToken)
	res, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(res.Body)
	_ = res.Body.Close()
	if res.StatusCode != 200 || !bytes.Contains(body, []byte("tenant_id")) {
		t.Fatalf("me: %d %s", res.StatusCode, body)
	}
	// Admin surfaces are reachable for the platform admin and protected from
	// the tenant admin; this also proves the flattened admin routes registered.
	for _, path := range []string{"/v1/admin/config", "/v1/admin/limits", "/v1/admin/usage", "/v1/admin/audit", "/v1/admin/alerts"} {
		req, _ := http.NewRequest(http.MethodGet, ts.URL+path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		_ = res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("%s as platform admin: %d %s", path, res.StatusCode, b)
		}
	}
	// Global config is platform-admin only; tenant-scoped admin surfaces are
	// available to the tenant admin.
	req, _ = http.NewRequest(http.MethodGet, ts.URL+"/v1/admin/config", nil)
	req.Header.Set("Authorization", "Bearer "+ownerToken)
	res, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusForbidden {
		t.Fatalf("global config as tenant admin: %d", res.StatusCode)
	}
	for _, path := range []string{"/v1/admin/limits", "/v1/admin/usage", "/v1/admin/audit", "/v1/admin/alerts"} {
		req, _ := http.NewRequest(http.MethodGet, ts.URL+path, nil)
		req.Header.Set("Authorization", "Bearer "+ownerToken)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("%s as tenant admin: %d", path, res.StatusCode)
		}
	}
	// Data-model surfaces are reachable and /me reflects app visibility.
	var app struct {
		ID string `json:"id"`
	}
	doJSON(t, http.MethodPost, ts.URL+"/v1/apps", ownerToken, `{"name":"wiring-app"}`, http.StatusCreated, &app)
	if app.ID == "" {
		t.Fatal("app id empty")
	}
	req, _ = http.NewRequest(http.MethodGet, ts.URL+"/v1/auth/me", nil)
	req.Header.Set("Authorization", "Bearer "+ownerToken)
	res, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(res.Body)
	_ = res.Body.Close()
	if !bytes.Contains(body, []byte("wiring-app")) {
		t.Fatalf("me apps missing app: %s", body)
	}
	var table struct {
		ID string `json:"id"`
	}
	doJSON(t, http.MethodPost, ts.URL+"/v1/apps/"+app.ID+"/tables", ownerToken, `{"name":"wiring-table"}`, http.StatusCreated, &table)
	if table.ID == "" {
		t.Fatal("table id empty")
	}
	var field struct {
		ID string `json:"id"`
	}
	doJSON(t, http.MethodPost, ts.URL+"/v1/tables/"+table.ID+"/fields", ownerToken, `{"name":"amount","type":"number"}`, http.StatusCreated, &field)
	if field.ID == "" {
		t.Fatal("field id empty")
	}
	var record struct {
		ID      string `json:"id"`
		Version int    `json:"version"`
	}
	recBody := `{"data":{"` + field.ID + `":"42"}}`
	doJSON(t, http.MethodPost, ts.URL+"/v1/tables/"+table.ID+"/records", ownerToken, recBody, http.StatusCreated, &record)
	if record.ID == "" || record.Version != 1 {
		t.Fatalf("record: %+v", record)
	}
	var viewList struct {
		Items []struct {
			ID string `json:"id"`
		} `json:"items"`
	}
	doJSON(t, http.MethodGet, ts.URL+"/v1/tables/"+table.ID+"/views", ownerToken, "", http.StatusOK, &viewList)
	if len(viewList.Items) == 0 {
		t.Fatal("default view missing")
	}
	req, _ = http.NewRequest(http.MethodGet, ts.URL+"/v1/views/"+viewList.Items[0].ID+"/records", nil)
	req.Header.Set("Authorization", "Bearer "+ownerToken)
	res, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	viewBody, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if res.StatusCode != http.StatusOK || !bytes.Contains(viewBody, []byte("items")) {
		t.Fatalf("view records: %d %s", res.StatusCode, viewBody)
	}
	req, _ = http.NewRequest(http.MethodGet, ts.URL+"/v1/tables/"+table.ID+"/records/"+record.ID, nil)
	req.Header.Set("Authorization", "Bearer "+ownerToken)
	res, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	readBody, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if res.StatusCode != http.StatusOK || !bytes.Contains(readBody, []byte(`"42"`)) {
		t.Fatalf("read record: %d %s", res.StatusCode, readBody)
	}
	req, _ = http.NewRequest(http.MethodGet, ts.URL+"/v1/tables/"+table.ID+"/records", nil)
	req.Header.Set("Authorization", "Bearer "+ownerToken)
	res, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	listBody, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if res.StatusCode != http.StatusOK || !bytes.Contains(listBody, []byte("items")) {
		t.Fatalf("list records: %d %s", res.StatusCode, listBody)
	}
}

func doJSON(t *testing.T, method, url, token, body string, want int, out any) {
	t.Helper()
	req, err := http.NewRequest(method, url, bytes.NewReader([]byte(body)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if res.StatusCode != want {
		t.Fatalf("%s %s = %d want %d: %s", method, url, res.StatusCode, want, b)
	}
	if out != nil {
		if err := json.Unmarshal(b, out); err != nil {
			t.Fatalf("decode %s: %v (%s)", url, err, b)
		}
	}
}
