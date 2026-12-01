package app_test

import (
	"net/http"
	"os"
	"sort"
	"strings"
	"testing"

	"github.com/bitnp/onp-backend/internal/platform/httpx"
	"gopkg.in/yaml.v3"
)

// This file is the single difference gate between the code route table and the
// REST specification (docs/api/openapi.yaml). It compares two independently
// maintained sources and fails when they disagree about what the service
// serves, so neither the registrations nor the document can drift unnoticed.
//
// Normalization rules, applied to both sides before comparing:
//
//  1. The method is upper-cased.
//  2. The /v1 version prefix is removed. httpx.Route.Path is already relative to
//     it; specification paths are relative too, but a /v1-prefixed entry is
//     accepted and normalized rather than reported as missing.
//  3. Every path parameter is renamed to {param}: /tables/{table_id}/records and
//     /tables/{id}/records describe the same route. The code keeps chi names and
//     the specification keeps resource names, so the names themselves are not
//     part of the contract.
//  4. A trailing slash is removed: the three list roots were once registered as
//     Route("/x") + Get("/") and now live only in the canonical, slash-free form.
//
// The gate deliberately skips a handful of operations; see diffExclusions and
// docs/api/routes.md for why each one is outside the REST difference.

// normalizedOperations reduces a route table to the comparable key set: the
// method, a space and the normalized path.
func normalizedOperations(routes httpx.Routes) map[string]httpx.AuthKind {
	set := make(map[string]httpx.AuthKind, len(routes))
	for _, route := range routes {
		set[normalizeOperation(route.Method, route.Path)] = route.Auth
	}
	return set
}

// normalizeOperation applies the file-level normalization rules to one
// method+path pair.
func normalizeOperation(method, path string) string {
	return strings.ToUpper(method) + " " + normalizePath(path)
}

// normalizePath applies normalization rules 2-4.
func normalizePath(path string) string {
	if path == httpx.APIPrefix {
		return "/"
	}
	path = strings.TrimPrefix(path, httpx.APIPrefix+"/")
	path = strings.TrimSuffix(path, "/")
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	var b strings.Builder
	inParameter := false
	for _, r := range path {
		switch {
		case r == '{':
			inParameter = true
			b.WriteString("{param}")
		case r == '}':
			inParameter = false
		case !inParameter:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// mountedOperations reads the production route table with zero-value services.
// Routes only builds method values, so the table is readable without a
// database; that is the same seam route_table_test.go uses.
func mountedOperations(t *testing.T) map[string]httpx.AuthKind {
	t.Helper()
	return normalizedOperations(routeTable(t))
}

// diffExclusions are the operations the difference gate deliberately skips
// (spec D6). Each entry records the side of the comparison that must hold it,
// so an exclusion cannot rot into silence: once the operation moves, the gate
// asks for the exclusion to be removed. The human-readable reasons live in
// docs/api/routes.md.
var diffExclusions = map[string]struct {
	mounted bool
	why     string
}{
	"GET /collab": {
		mounted: true,
		why:     "WebSocket handshake, self-authenticating, documented in prose instead of the REST paths",
	},
	"GET /healthz": {
		mounted: false,
		why:     "plain-text liveness probe registered outside the versioned router",
	},
	"GET /readyz": {
		mounted: false,
		why:     "plain-text readiness probe registered outside the versioned router",
	},
}

// excludedOperation reports whether the normalized key is skipped by the gate.
func excludedOperation(key string) bool {
	_, ok := diffExclusions[key]
	return ok
}

// openAPIOperation is one operation of the specification, reduced to what the
// gate asserts on.
type openAPIOperation struct {
	// milestone is the x-milestone flag: true means "released, must be
	// mounted"; false means "not in this milestone, must not be mounted".
	milestone bool
	// milestoneDeclared records whether the flag exists at all. A missing flag
	// is reported instead of being guessed at.
	milestoneDeclared bool
	// security is the operation-level security requirement list. A nil pointer
	// means the key is absent and the operation inherits the document default;
	// a pointer to an empty slice is an explicit `security: []`, which is how
	// the specification says "this operation is public".
	security *[]any
}

// requiresAuth reports whether the specification demands a credential for the
// operation, taking the document-level default into account.
func (op openAPIOperation) requiresAuth(documentSecurity *[]any) bool {
	if op.security != nil {
		return len(*op.security) > 0
	}
	return documentSecurity != nil && len(*documentSecurity) > 0
}

// openAPIOperations reads docs/api/openapi.yaml and returns every operation
// keyed by the normalized method+path pair.
func openAPIOperations(t *testing.T) (map[string]openAPIOperation, *[]any) {
	t.Helper()
	raw, err := os.ReadFile("../../docs/api/openapi.yaml")
	if err != nil {
		t.Fatalf("read the REST specification: %v", err)
	}
	var doc struct {
		Security *[]any                          `yaml:"security"`
		Paths    map[string]map[string]yaml.Node `yaml:"paths"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parse the REST specification: %v", err)
	}
	operations := make(map[string]openAPIOperation, 158)
	for path, pathItem := range doc.Paths {
		for method, node := range pathItem {
			if !isHTTPMethod(method) {
				// Path-level fields (parameters, summary, description) are not
				// operations.
				continue
			}
			var operation struct {
				Milestone *bool  `yaml:"x-milestone"`
				Security  *[]any `yaml:"security"`
			}
			if err := node.Decode(&operation); err != nil {
				t.Fatalf("parse %s %s: %v", method, path, err)
			}
			op := openAPIOperation{security: operation.Security}
			if operation.Milestone != nil {
				op.milestone = *operation.Milestone
				op.milestoneDeclared = true
			}
			operations[normalizeOperation(method, path)] = op
		}
	}
	return operations, doc.Security
}

// isHTTPMethod reports whether key names an operation rather than a path-level
// or extension field.
func isHTTPMethod(key string) bool {
	switch strings.ToUpper(key) {
	case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodHead, http.MethodOptions:
		return true
	default:
		return false
	}
}

// formatOperations renders a sorted list of normalized operations for a
// readable failure: one "METHOD /path" per line.
func formatOperations(keys []string) string {
	sort.Strings(keys)
	lines := make([]string, 0, len(keys))
	for _, key := range keys {
		lines = append(lines, "  "+key)
	}
	return strings.Join(lines, "\n")
}

// checkExclusions keeps the exclusion list honest: every entry must still
// describe reality, otherwise it is widening the gate for no reason.
func checkExclusions(t *testing.T, mounted map[string]httpx.AuthKind, spec map[string]openAPIOperation) {
	t.Helper()
	for key, exclusion := range diffExclusions {
		_, isMounted := mounted[key]
		_, isSpecified := spec[key]
		if exclusion.mounted && !isMounted {
			t.Errorf("%s is excluded as mounted, but the route table does not have it (%s)", key, exclusion.why)
		}
		if exclusion.mounted && isSpecified {
			t.Errorf("%s is excluded as absent from the REST specification, but it is documented there (%s)", key, exclusion.why)
		}
		if !exclusion.mounted && isMounted {
			t.Errorf("%s is excluded as unmounted, but the route table has it (%s)", key, exclusion.why)
		}
		if !exclusion.mounted && !isSpecified {
			t.Errorf("%s is excluded as unmounted but specified, yet the specification does not document it (%s)", key, exclusion.why)
		}
	}
}

// TestRoutesAreTheReleasedOperations is the first half of the two-way
// difference: the mounted set and the x-milestone=true set must be equal.
// A mounted route the specification still marks as future, and a released
// operation nothing mounts, both fail with the offending method+path.
func TestRoutesAreTheReleasedOperations(t *testing.T) {
	mounted := mountedOperations(t)
	spec, _ := openAPIOperations(t)
	checkExclusions(t, mounted, spec)

	var extra, missing, undeclared []string
	for key := range mounted {
		if excludedOperation(key) {
			continue
		}
		op, ok := spec[key]
		switch {
		case !ok:
			extra = append(extra, key)
		case !op.milestoneDeclared:
			undeclared = append(undeclared, key)
		case !op.milestone:
			extra = append(extra, key)
		}
	}
	for key, op := range spec {
		if excludedOperation(key) || !op.milestoneDeclared || !op.milestone {
			continue
		}
		if _, ok := mounted[key]; !ok {
			missing = append(missing, key)
		}
	}

	if len(extra) > 0 {
		t.Errorf("the route table mounts operations the specification does not release (x-milestone: true):\n%s", formatOperations(extra))
	}
	if len(missing) > 0 {
		t.Errorf("the specification releases operations (x-milestone: true) that the route table does not mount:\n%s", formatOperations(missing))
	}
	if len(undeclared) > 0 {
		t.Errorf("these mounted operations carry no x-milestone flag in the specification:\n%s", formatOperations(undeclared))
	}
}

// TestRoutesDoNotMountFutureOperations is the second half of the difference:
// an operation the specification still declares future (x-milestone: false)
// must not be reachable, otherwise the milestone flag is a lie.
func TestRoutesDoNotMountFutureOperations(t *testing.T) {
	mounted := mountedOperations(t)
	spec, _ := openAPIOperations(t)

	var mountedFuture []string
	for key := range mounted {
		if excludedOperation(key) {
			continue
		}
		op, ok := spec[key]
		if ok && op.milestoneDeclared && !op.milestone {
			mountedFuture = append(mountedFuture, key)
		}
	}
	if len(mountedFuture) > 0 {
		t.Errorf("the route table mounts operations the specification declares future (x-milestone: false):\n%s", formatOperations(mountedFuture))
	}
}

// TestRoutesAuthMatchesOpenAPISecurity keeps the authentication requirement of
// the route table and the security requirement of the specification in step,
// for every mounted operation the specification documents. A public route
// (AuthNone) must say `security: []`; an authenticated route must declare a
// requirement, either its own or the document default.
func TestRoutesAuthMatchesOpenAPISecurity(t *testing.T) {
	mounted := mountedOperations(t)
	spec, documentSecurity := openAPIOperations(t)

	var mismatches []string
	for key, auth := range mounted {
		if excludedOperation(key) {
			continue
		}
		op, ok := spec[key]
		if !ok {
			// Reported by TestRoutesAreTheReleasedOperations; the two sets
			// are not comparable here.
			continue
		}
		switch auth {
		case httpx.AuthNone:
			if op.requiresAuth(documentSecurity) {
				mismatches = append(mismatches, key+": the route is public (AuthNone) but the specification requires a credential; add `security: []`")
			}
		case httpx.AuthRequired:
			if !op.requiresAuth(documentSecurity) {
				mismatches = append(mismatches, key+": the route requires a credential but the specification declares it public")
			}
		}
	}
	if len(mismatches) > 0 {
		sort.Strings(mismatches)
		t.Errorf("the route table and the specification disagree about authentication:\n  %s", strings.Join(mismatches, "\n  "))
	}
}
