package httpx

import (
	"fmt"
	"net/http"
	"strings"
	"sync"

	"github.com/go-chi/chi/v5"
)

// APIPrefix is the version prefix every REST route of the service sits under.
// A Route.Path is always relative to it, so one table describes the mounted
// routes and the public-path predicate without repeating the prefix.
const APIPrefix = "/v1"

// AuthKind says whether a route requires a bearer token. AuthRequired is the
// zero value: a slice must opt a route out of authentication explicitly.
type AuthKind int

const (
	// AuthRequired is the default: the route runs behind the server's bearer
	// authentication middleware.
	AuthRequired AuthKind = iota
	// AuthNone marks a route that authenticates itself (the credential
	// endpoints) or terminates its own transport (the collaboration
	// handshake). The root composition derives the middleware's public set
	// from exactly these entries.
	AuthNone
)

// BodyKind says how the route frames its request and response bodies. It
// decides which request-body middleware Mount installs for the entry, so a
// route cannot be mounted with a body policy the table does not describe.
type BodyKind int

const (
	// BodyJSON is the default: write methods must carry application/json and
	// the body is capped at the composition default (server.Config.MaxBodyBytes).
	BodyJSON BodyKind = iota
	// BodyMultipart accepts a multipart/form-data upload. The media-type gate is
	// skipped and the cap is the route's own MaxBody, because an upload is
	// several orders of magnitude larger than a JSON request.
	BodyMultipart
	// BodyStream writes its response directly and reads no request body: no
	// media-type gate and no cap. It exists for the streaming downloads.
	BodyStream
)

// Route is one REST route, described independently of the router that mounts
// it: the slice owns the method, path, authentication requirement and handler,
// and the composition root owns the mounting.
type Route struct {
	// Method is the HTTP method, one of http.MethodGet and friends.
	Method string
	// Path is the full path after APIPrefix, with chi parameters kept
	// verbatim: "/tables/{table_id}/records".
	Path string
	// Auth is the authentication requirement of the route.
	Auth AuthKind
	// Body is the request-body framing of the route. The zero value is
	// BodyJSON, so an entry that says nothing keeps the JSON contract.
	Body BodyKind
	// MaxBody caps the request body in bytes for this route. Zero means the
	// composition default; it is only meaningful for BodyJSON and
	// BodyMultipart, since BodyStream reads no body.
	MaxBody int64
	// Handler serves the route.
	Handler http.HandlerFunc
}

// Routes is an ordered route table.
type Routes []Route

// Get, Post, Put, Patch and Delete declare an authenticated route. Call
// Public on the result to opt it out of bearer authentication.
func Get(path string, h http.HandlerFunc) Route   { return route(http.MethodGet, path, h) }
func Post(path string, h http.HandlerFunc) Route  { return route(http.MethodPost, path, h) }
func Put(path string, h http.HandlerFunc) Route   { return route(http.MethodPut, path, h) }
func Patch(path string, h http.HandlerFunc) Route { return route(http.MethodPatch, path, h) }
func Delete(path string, h http.HandlerFunc) Route {
	return route(http.MethodDelete, path, h)
}

func route(method, path string, h http.HandlerFunc) Route {
	return Route{Method: method, Path: path, Auth: AuthRequired, Handler: h}
}

// Public marks the route as self-authenticating: it is reachable without a
// bearer token and the root composition adds it to the middleware's public
// set.
func (r Route) Public() Route {
	r.Auth = AuthNone
	return r
}

// Multipart marks the route as a multipart upload capped at maxBody bytes. The
// JSON media-type gate does not apply, so an upload route is not refused with
// 415 by the shared middleware.
func (r Route) Multipart(maxBody int64) Route {
	r.Body = BodyMultipart
	r.MaxBody = maxBody
	return r
}

// Stream marks the route as a direct response writer: no media-type gate and no
// request-body cap, because the handler streams its response instead of
// decoding a body.
func (r Route) Stream() Route {
	r.Body = BodyStream
	return r
}

// RequestPath is the path the router matches, including the version prefix.
func (r Route) RequestPath() string { return APIPrefix + r.Path }

// Mount registers every route on r, which must already be the versioned
// router. It is the single place the table becomes chi registrations: one
// r.Method call per entry, so a table is all a slice needs to expose.
//
// Mount is also where the table publishes what it declared: every entry's body
// policy goes into the registry PolicyFor reads, so a middleware that runs
// before the route chain (the idempotency layer on /v1) can ask the route what
// its body allows instead of copying the table's rules.
func Mount(r chi.Router, routes []Route) {
	registerPolicies(routes)
	for _, route := range routes {
		r.Method(route.Method, route.Path, route.mounted())
	}
}

// mounted returns the handler with the request-body middleware of the route's
// Body kind around it. It is the only place that decision is made, so the
// registrations and the table cannot disagree about a route's body policy.
func (r Route) mounted() http.Handler {
	switch r.Body {
	case BodyStream:
		return r.Handler
	case BodyMultipart:
		return r.limited(r.Handler)
	default:
		// The JSON gate is inner: an oversized body still ends as a 413 from
		// the body gate when the media type is wrong, and as a 415 otherwise.
		return r.limited(RequireJSON(r.Handler))
	}
}

// limited installs the route's body gate around h. The cap is resolved per
// request, because a route without MaxBody inherits the composition default the
// composition root publishes on the request rather than a process-wide value.
func (r Route) limited(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		limitBody(w, req, r.bodyCap(req), h)
	})
}

// bodyCap is the effective request-body cap of the route for this request.
func (r Route) bodyCap(req *http.Request) int64 {
	if r.MaxBody > 0 {
		return r.MaxBody
	}
	return compositionBodyLimit(req)
}

// Mount registers the table on r.
func (rs Routes) Mount(r chi.Router) { Mount(r, rs) }

// policyEntry is one compiled route pattern and the body policy it declared.
type policyEntry struct {
	segments []string
	policy   BodyPolicy
	// parameterised marks a pattern with a router parameter, so a literal
	// pattern of the same method wins the match, as it does in the router.
	parameterised bool
}

// policyRegistry is the published body policy of every mounted route. It is a
// process-wide snapshot written once per Mount and only read while serving; a
// pattern that is already registered keeps its first policy, so a later table
// cannot silently redefine a route another one already published.
var policyRegistry struct {
	mu       sync.RWMutex
	byMethod map[string][]policyEntry
	seen     map[string]struct{}
}

// registerPolicies publishes the declared policy of every entry. The declared
// MaxBody is kept as declared (0 included): the composition default is a
// per-request value, so it is resolved in PolicyFor, not here.
func registerPolicies(routes []Route) {
	policyRegistry.mu.Lock()
	defer policyRegistry.mu.Unlock()
	if policyRegistry.byMethod == nil {
		policyRegistry.byMethod = make(map[string][]policyEntry, len(routes))
		policyRegistry.seen = make(map[string]struct{}, len(routes))
	}
	for _, route := range routes {
		key := route.Method + " " + route.RequestPath()
		if _, ok := policyRegistry.seen[key]; ok {
			continue
		}
		policyRegistry.seen[key] = struct{}{}
		segments, parameterised := compilePattern(route.RequestPath())
		policyRegistry.byMethod[route.Method] = append(policyRegistry.byMethod[route.Method], policyEntry{
			segments:      segments,
			policy:        BodyPolicy{Kind: route.Body, MaxBody: route.MaxBody},
			parameterised: parameterised,
		})
	}
}

// lookupPolicy matches one request against the patterns published for its
// method. A literal pattern is tried first, then a parameterised one, which is
// the precedence the router itself applies.
func lookupPolicy(method, path string) (BodyPolicy, bool) {
	policyRegistry.mu.RLock()
	defer policyRegistry.mu.RUnlock()
	entries := policyRegistry.byMethod[method]
	segments := splitPath(path)
	for _, literalOnly := range []bool{true, false} {
		for _, entry := range entries {
			if entry.parameterised == literalOnly && segmentsMatch(entry.segments, segments) {
				return entry.policy, true
			}
		}
	}
	return BodyPolicy{}, false
}

// compilePattern turns a request path into the segments the matcher compares,
// reporting whether any segment is a router parameter.
func compilePattern(path string) ([]string, bool) {
	segments := splitPath(path)
	parameterised := false
	for _, segment := range segments {
		if isParameter(segment) {
			parameterised = true
			break
		}
	}
	return segments, parameterised
}

func splitPath(path string) []string {
	return strings.Split(strings.TrimPrefix(path, "/"), "/")
}

func isParameter(segment string) bool {
	return strings.HasPrefix(segment, "{") && strings.HasSuffix(segment, "}")
}

// segmentsMatch compares one compiled pattern with one request path: a
// parameter segment matches any non-empty path segment.
func segmentsMatch(pattern, path []string) bool {
	if len(pattern) != len(path) {
		return false
	}
	for i, want := range pattern {
		if isParameter(want) {
			if path[i] == "" {
				return false
			}
			continue
		}
		if want != path[i] {
			return false
		}
	}
	return true
}

// PublicPaths reports the requests that skip bearer authentication: exactly
// the AuthNone entries of the table, matched by method and by route pattern.
//
// The comparison is against the pattern, not the registration key: a path
// parameter stands for any concrete segment, so a public "/public/{share_id}"
// is public for the request "/v1/public/abc123". Comparing the literal key
// instead answered 401 for every parameterised public route; the three public
// routes of the current table are static, which is why the defect stayed
// invisible until the first parameterised one was declared.
func (rs Routes) PublicPaths() func(*http.Request) bool {
	public := make(map[string][][]string, len(rs))
	for _, route := range rs {
		if route.Auth == AuthNone {
			public[route.Method] = append(public[route.Method], splitPath(route.RequestPath()))
		}
	}
	return func(r *http.Request) bool {
		segments := splitPath(r.URL.Path)
		for _, pattern := range public[r.Method] {
			if segmentsMatch(pattern, segments) {
				return true
			}
		}
		return false
	}
}

// Validate reports the table defects the router cannot recover from: a missing
// method, path or handler, a path that is not relative to APIPrefix, an
// unknown authentication kind and a duplicate method+path pair. The
// composition root refuses to start on a malformed table instead of letting
// chi panic or silently shadow a route.
func (rs Routes) Validate() error {
	seen := make(map[string]struct{}, len(rs))
	for i, route := range rs {
		if route.Method == "" {
			return fmt.Errorf("route %d (%s): empty method", i, route.Path)
		}
		switch route.Path {
		case "":
			return fmt.Errorf("route %d (%s): empty path", i, route.Method)
		case APIPrefix:
			return fmt.Errorf("route %d (%s): path must be relative to %s", i, route.Method, APIPrefix)
		}
		if !strings.HasPrefix(route.Path, "/") {
			return fmt.Errorf("route %d (%s): path %q must start with %q", i, route.Method, route.Path, "/")
		}
		if strings.HasPrefix(route.Path, APIPrefix+"/") {
			return fmt.Errorf("route %d (%s): path %q must be relative to %s", i, route.Method, route.Path, APIPrefix)
		}
		if route.Handler == nil {
			return fmt.Errorf("route %d (%s %s): nil handler", i, route.Method, route.Path)
		}
		switch route.Auth {
		case AuthRequired, AuthNone:
		default:
			return fmt.Errorf("route %d (%s %s): unknown auth kind %d", i, route.Method, route.Path, route.Auth)
		}
		switch route.Body {
		case BodyJSON, BodyMultipart, BodyStream:
		default:
			return fmt.Errorf("route %d (%s %s): unknown body kind %d", i, route.Method, route.Path, route.Body)
		}
		if route.MaxBody < 0 {
			return fmt.Errorf("route %d (%s %s): negative body cap %d", i, route.Method, route.Path, route.MaxBody)
		}
		if route.Body == BodyStream && route.MaxBody > 0 {
			return fmt.Errorf("route %d (%s %s): a stream route reads no body, so it cannot cap one", i, route.Method, route.Path)
		}
		key := route.Method + " " + route.Path
		if _, ok := seen[key]; ok {
			return fmt.Errorf("duplicate route %s", key)
		}
		seen[key] = struct{}{}
	}
	return nil
}
