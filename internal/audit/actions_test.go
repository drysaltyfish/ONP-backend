package audit_test

import (
	"reflect"
	"testing"

	"github.com/bitnp/onp-backend/internal/audit"
)

// Every audit call point shipped by slices 02-04 must resolve in the shared
// registry; an action that is missing here would be rejected at write time.
func TestRegistryCoversIdentityActions(t *testing.T) {
	reg := audit.DefaultRegistry()
	want := map[string]string{
		"auth.logout":         "user",
		"auth.refresh_reused": "refresh_token",
		"tenant.create":       "tenant",
		"tenant.update":       "tenant",
		"user.create":         "user",
		"user.update":         "user",
		"user.password_reset": "user",
		"group.create":        "group",
		"group.rename":        "group",
		"group.delete":        "group",
		"group.member_add":    "group",
		"group.member_remove": "group",
	}
	for name, resource := range want {
		spec, ok := reg.Lookup(name)
		if !ok {
			t.Fatalf("action %q is not registered", name)
		}
		if spec.ResourceType != resource {
			t.Fatalf("action %q resource_type = %q, want %q", name, spec.ResourceType, resource)
		}
	}
}

// Platform-scope configuration writes carry no tenant; the registry must admit
// them or the audit entry rolls the business transaction back.
func TestConfigActionsAllowPlatformScope(t *testing.T) {
	reg := audit.DefaultRegistry()
	for _, name := range []string{"config.write", "config.update", "config.rollback"} {
		spec, ok := reg.Lookup(name)
		if !ok {
			t.Fatalf("action %q is not registered", name)
		}
		if !spec.AllowSystem {
			t.Fatalf("action %q must allow a tenantless (platform) event", name)
		}
	}
}

func TestRegistryRejectsUnknownAction(t *testing.T) {
	reg := audit.DefaultRegistry()
	if _, ok := reg.Lookup("nope.unknown"); ok {
		t.Fatal("unknown action must not resolve")
	}
	if _, _, err := reg.Summarize("nope.unknown", nil, nil); err == nil {
		t.Fatal("summarizing an unregistered action must fail")
	}
}

func TestSummarizeKeepsOnlyRegisteredFields(t *testing.T) {
	reg := audit.DefaultRegistry()
	before, after, err := reg.Summarize("user.update",
		map[string]any{"email": "a@example.test", "status": "active", "password_hash": "$argon2id$x", "nickname": "nick"},
		map[string]any{"email": "b@example.test", "status": "disabled", "scopes": []string{"member"}},
	)
	if err != nil {
		t.Fatalf("summarize: %v", err)
	}
	wantBefore := map[string]any{"email": "a@example.test", "status": "active"}
	wantAfter := map[string]any{"email": "b@example.test", "status": "disabled", "scopes": []string{"member"}}
	if !reflect.DeepEqual(before, any(wantBefore)) {
		t.Fatalf("before summary = %#v, want %#v", before, wantBefore)
	}
	if !reflect.DeepEqual(after, any(wantAfter)) {
		t.Fatalf("after summary = %#v, want %#v", after, wantAfter)
	}
}

func TestSummarizeDropsSecretsFromAnyShape(t *testing.T) {
	reg := audit.DefaultRegistry()
	// An action without a field whitelist still must never persist secrets.
	_, after, err := reg.Summarize("auth.logout", nil, map[string]any{
		"password": "hunter2", "access_token": "tok", "authorization": "Bearer x",
		"revoked": 3,
	})
	if err != nil {
		t.Fatalf("summarize: %v", err)
	}
	m, ok := after.(map[string]any)
	if !ok {
		t.Fatalf("after = %#v, want map", after)
	}
	for _, key := range []string{"password", "access_token", "authorization"} {
		if _, found := m[key]; found {
			t.Fatalf("secret key %q survived summarization: %#v", key, m)
		}
	}
	if m["revoked"] != 3 {
		t.Fatalf("revoked = %#v, want 3", m["revoked"])
	}
}

func TestSummarizeEmptyMapsCollapseToNil(t *testing.T) {
	reg := audit.DefaultRegistry()
	before, after, err := reg.Summarize("group.rename", map[string]any{}, map[string]any{"name": "ops"})
	if err != nil {
		t.Fatalf("summarize: %v", err)
	}
	if before != nil {
		t.Fatalf("empty before = %#v, want nil", before)
	}
	if !reflect.DeepEqual(after, any(map[string]any{"name": "ops"})) {
		t.Fatalf("after = %#v", after)
	}
}
