package httpx

import (
	"fmt"
	"net/http"
	"strings"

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
func Mount(r chi.Router, routes []Route) {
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
		return BodyLimit(r.bodyCap())(r.Handler)
	default:
		// The JSON gate is inner: an oversized body still ends as a 413 from
		// LimitBody when the media type is wrong, and as a 415 otherwise.
		return BodyLimit(r.bodyCap())(RequireJSON(r.Handler))
	}
}

// bodyCap is the effective request-body cap of the route.
func (r Route) bodyCap() int64 {
	if r.MaxBody > 0 {
		return r.MaxBody
	}
	return DefaultBodyLimit()
}

// Mount registers the table on r.
func (rs Routes) Mount(r chi.Router) { Mount(r, rs) }

// PublicPaths reports the requests that skip bearer authentication: exactly
// the AuthNone entries of the table, matched by method and full path.
func (rs Routes) PublicPaths() func(*http.Request) bool {
	public := make(map[string]struct{}, len(rs))
	for _, route := range rs {
		if route.Auth == AuthNone {
			public[route.Method+" "+route.RequestPath()] = struct{}{}
		}
	}
	return func(r *http.Request) bool {
		_, ok := public[r.Method+" "+r.URL.Path]
		return ok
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
