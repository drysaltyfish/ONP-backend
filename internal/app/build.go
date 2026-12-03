package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/bitnp/onp-backend/internal/audit"
	"github.com/bitnp/onp-backend/internal/collab"
	"github.com/bitnp/onp-backend/internal/comments"
	"github.com/bitnp/onp-backend/internal/configsvc"
	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/identity"
	"github.com/bitnp/onp-backend/internal/io"
	"github.com/bitnp/onp-backend/internal/link"
	"github.com/bitnp/onp-backend/internal/notifications"
	"github.com/bitnp/onp-backend/internal/platform/clock"
	"github.com/bitnp/onp-backend/internal/platform/events"
	"github.com/bitnp/onp-backend/internal/platform/httpx"
	"github.com/bitnp/onp-backend/internal/platform/idgen"
	"github.com/bitnp/onp-backend/internal/platform/jobs"
	"github.com/bitnp/onp-backend/internal/platform/server"
	"github.com/bitnp/onp-backend/internal/policy"
	"github.com/bitnp/onp-backend/internal/query"
	"github.com/bitnp/onp-backend/internal/records"
	"github.com/bitnp/onp-backend/internal/search"
	"github.com/bitnp/onp-backend/internal/views"
	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type retentionFunc func() int

func (f retentionFunc) AuditRetentionDays() int { return f() }

// pageLimitsFunc adapts a closure to pagination.LimitProvider. The audit slice
// is built before the configuration service (their dependency cycle is broken
// by a lazy provider), so its page cap resolves through this seam: a zero
// answer keeps the protocol maximum until the configuration service exists.
type pageLimitsFunc func(tenantID string) int

func (f pageLimitsFunc) PageLimit(tenantID string) int { return f(tenantID) }

type usageFunc func(ctx context.Context, tenantID string) (configsvc.Usage, error)

func (f usageFunc) Usage(ctx context.Context, tenantID string) (configsvc.Usage, error) {
	return f(ctx, tenantID)
}

type limitsAdapter struct{ svc *configsvc.Service }

func (a limitsAdapter) SetTenantLimits(ctx context.Context, actor identity.Actor, tenantID string, limits map[string]int) error {
	_, err := a.svc.SetTenantLimits(ctx, configsvc.Actor{
		UserID: actor.UserID, TenantID: actor.TenantID, Scopes: actor.Scopes,
	}, tenantID, limits)
	return err
}

// Deps is the service composition input. Pool is required; Log, Clock and IDs
// fall back to each service's production default when left zero.
type Deps struct {
	Pool *pgxpool.Pool
	Log  *slog.Logger
	// Clock and IDs are passed through to every service that keeps time or
	// mints identifiers.
	Clock clock.Clock
	IDs   idgen.Generator
	// CursorSecret signs query cursors and JWTSecret signs session tokens.
	CursorSecret []byte
	JWTSecret    string
	// ArtifactDir is the root of the job artifact store; empty falls back to
	// ARTIFACT_DIR and then to the documented default.
	ArtifactDir string
}

// Runtime is the assembled service graph. Build only wires services; starting
// their background loops and mounting routes is the caller's job.
type Runtime struct {
	Audit         *audit.Service
	Config        *configsvc.Service
	Policy        *policy.Service
	Data          *data.Service
	Records       *records.Service
	Query         *query.Service
	Views         *views.Service
	Comments      *comments.Service
	Notifications *notifications.Service
	Collab        *collab.Service
	// Jobs is the asynchronous task framework (import, export, restore,
	// reindex). Its worker pool is started by the composition root.
	Jobs *jobs.Service
	// Search is the full-table search slice of ticket 17: the index writer of the
	// record write path, the readiness gate of the search endpoint and the
	// rebuild job. Its handler is registered on Jobs like every other slice.
	Search *search.Service
	// IO is the data in/out slice: the export pipeline and the CSV import
	// (upload, dry-run report, single-transaction write). Both handlers are
	// registered on Jobs, so the worker pool and the endpoints are always wired
	// together.
	IO *io.Service
	// AuditExport is the asynchronous audit export endpoint; it shares the task
	// framework and the audit slice's filter.
	AuditExport *audit.AsyncExport
	// Identity issues and validates sessions; callers need it for Bootstrap.
	Identity *identity.Service
	// Link is the relation repair task of ticket 02. The root composition runs it
	// daily; tests drive it through this field.
	Link          *link.Repairer
	Bus           *events.Bus
	Authenticator server.Authenticator
	// Ready reports whether the process can accept traffic. Build leaves it
	// nil so Serve answers from the pool; the root composition overrides it
	// with the migration result, so a failed migration still serves liveness
	// but reports 503 readiness.
	Ready func(context.Context) error
	// Mount registers the route table on the versioned router. It is derived
	// from Routes, so the registrations, the public-path predicate and the
	// table itself cannot drift apart.
	Mount func(chi.Router)
	// pool is the database handle Build received. Serve uses it for the
	// idempotency store; Close never closes it, the caller owns the pool.
	pool *pgxpool.Pool
}

// Build assembles the service graph. It performs no migration, no listener and
// no signal handling, and it does not start background loops: the caller owns
// Bus/Audit/Config startup and shutdown.
//
// The construction order is a consequence of the Deps types, not of a comment:
// a service that needs another one receives it as constructor input, so no step
// relies on a Set* call made later. Each constructor also refuses a missing
// required seam, so a graph that forgets one fails here, naming it, instead of
// serving a request-time 500 (ticket 39). The only post-construction bindings
// are the two real dependency cycles (records→collab and records→link's
// validator) and the data-model hook set; records.Ready verifies the former
// before Build returns, and the hook set is composed and installed exactly once.
func Build(ctx context.Context, d Deps) (*Runtime, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if d.Pool == nil {
		return nil, errors.New("app: Deps.Pool is required")
	}
	pool, log, clk, ids := d.Pool, d.Log, d.Clock, d.IDs

	// Audit retention and config reference each other: the audit service needs
	// the effective retention value, the config service needs the audit sink.
	// A lazy provider breaks the construction cycle without a second config
	// store.
	var cfgSvc *configsvc.Service
	var dataSvc *data.Service
	var collabSvc *collab.Service
	auditSvc, err := audit.New(audit.Deps{
		Pool:         pool,
		Log:          log,
		Clock:        clk,
		IDs:          ids,
		CursorSecret: d.CursorSecret,
		Retention: retentionFunc(func() int {
			if cfgSvc == nil {
				return 180
			}
			return int(cfgSvc.Limits().Limit("", configsvc.KeyAuditRetentionDays))
		}),
		PageLimits: pageLimitsFunc(func(tenantID string) int {
			if cfgSvc == nil {
				return 0
			}
			return cfgSvc.Limits().PageLimit(tenantID)
		}),
	})
	if err != nil {
		return nil, err
	}
	cfgSvc = configsvc.New(configsvc.Deps{
		Pool: pool, Audit: auditSvc, Log: log, Clock: clk,
		Usage: usageFunc(func(ctx context.Context, tenantID string) (configsvc.Usage, error) {
			if dataSvc == nil {
				return configsvc.Usage{}, nil
			}
			usage, err := dataSvc.Usage(ctx, tenantID)
			if err != nil {
				return usage, err
			}
			if collabSvc != nil {
				// Live collaboration connections are counted by the channel.
				usage.CollabConnections = collabSvc.Connections(tenantID)
			}
			return usage, nil
		}),
	})
	signer, err := identity.NewSigner([]byte(d.JWTSecret))
	if err != nil {
		return nil, err
	}
	checkers := data.NewCheckers(pool)
	policySvc := policy.New(policy.Deps{
		Pool: pool, Audit: auditSvc, Log: log, Clock: clk, IDs: ids, CacheTTL: 5 * time.Second,
		Fields: checkers, Resources: checkers, PageLimits: cfgSvc.Limits(),
	})
	// The field type registry is the one declaration set of this build: the
	// fourteen M1 types plus the relation types the link slice declares. Every
	// service below receives it, so a definition validated by one slice is
	// normalized and indexed by the same declarations (ticket 06).
	registry, err := fieldtype.New(append(fieldtype.M1Registrations(), link.Registrations()...)...)
	if err != nil {
		return nil, err
	}
	// The job framework is a constructor input of the slices that queue work
	// (search, restore, import/export, audit export), so it is built before them
	// instead of being patched in afterwards: it needs only the pool, the audit
	// sink and the limits provider.
	jobsSvc := jobs.New(jobs.Deps{
		Pool: pool, Log: log, Clock: clk, IDs: ids, Audit: auditSvc,
		Limits: cfgSvc.Limits(), Dir: d.ArtifactDir,
	})
	// The tokenizer is built once for the process and shared by the index writer
	// and the query path, so both sides of a match live in one token space. The
	// composition fails here on a broken SEARCH_DICT_PATH instead of on the first
	// search. Search imports neither records nor query, so both receive it as a
	// constructor input.
	tokenizer, err := search.Default()
	if err != nil {
		return nil, err
	}
	searchSvc, err := search.New(search.Deps{
		Pool: pool, Log: log, Clock: clk, Tokenizer: tokenizer,
		// Jobs makes the rebuild a task like every other bulk operation; Config
		// stores the per-tenant search model.
		Jobs: jobsSvc, Config: cfgSvc, Audit: auditSvc, Alert: auditSvc,
	})
	if err != nil {
		return nil, err
	}
	dataSvc, err = data.New(data.Deps{
		Pool: pool, Audit: auditSvc, Log: log, Clock: clk, IDs: ids,
		Policy: policySvc, Config: cfgSvc, Registry: registry,
	})
	if err != nil {
		return nil, err
	}
	// Relation values are derived from the edge table, so every write path goes
	// through the maintenance instead of storing the submitted set directly. The
	// maintainer needs only the registry and an id generator, so it is built
	// before the record service that receives it.
	relationMaintainer := link.NewMaintainer(link.Deps{Registry: registry, IDs: idgen.Or(ids)})
	recordsSvc, err := records.New(records.Deps{
		Pool: pool, Audit: auditSvc, Alert: auditSvc, Log: log, Clock: clk, IDs: ids,
		Policy: policySvc, Config: cfgSvc, Tables: dataSvc, Registry: registry,
		Relations: relationMaintainer, Jobs: jobsSvc, Search: searchSvc,
	})
	if err != nil {
		return nil, err
	}
	// Link targets are validated against the database inside the write
	// transaction (existence, deletion, tenant/application and row scope). The
	// validator imports records, so it is bound after construction instead of
	// being constructor input; Ready below refuses a graph that skips it.
	linkValidator := link.NewFieldValidator()
	recordsSvc.BindFieldValidator(link.NewValueValidator(link.Deps{
		Registry: registry, Targets: recordsSvc,
	}))
	// The notification inbox is written by the comment slice and read by the
	// recipient; it owns the rows and the read flag, not the mention decision.
	notificationsSvc := notifications.New(notifications.Deps{
		Pool: pool, Audit: auditSvc, Log: log, Clock: clk, IDs: ids, Config: cfgSvc,
	})
	// The repair task compares the derived relation snapshots with the edge table
	// and repairs them; app.Run schedules it daily.
	linkRepair := link.NewRepairer(link.RepairDeps{Pool: pool, Alert: auditSvc, Log: log})
	// Comments reuse the record read seam for visibility and the table action
	// family for authorization; they never write records. Mentions reuse the same
	// read seam for every mentioned principal, so a notification exists only for
	// a user who could already open the record.
	commentsSvc, err := comments.New(comments.Deps{
		Pool: pool, Audit: auditSvc, Log: log, Clock: clk, IDs: ids,
		Policy: policySvc, Records: recordsSvc, Notifications: notificationsSvc, Config: cfgSvc,
	})
	if err != nil {
		return nil, err
	}
	querySvc, err := query.New(query.Deps{
		Pool: pool, Log: log, Config: cfgSvc, Records: recordsSvc, CursorSecret: d.CursorSecret,
		Registry: registry,
		// Link cells are returned as {id,label,dangling} on every read path.
		Decorator: link.NewDecorator(link.Deps{
			Registry: registry, Targets: recordsSvc, Querier: pool,
		}),
		Searcher: searchSvc,
	})
	if err != nil {
		return nil, err
	}
	// The table-level restore compiles its stored row predicate through the
	// query slice's SQL adapter (ADR-0016): query imports records, so the
	// compiler is bound after construction like the publisher and the link
	// validator, and Ready below refuses a graph that serves without it.
	recordsSvc.BindRowScopeCompiler(querySvc)
	viewsSvc, err := views.New(views.Deps{
		Pool: pool, Audit: auditSvc, Log: log, Clock: clk, IDs: ids,
		Policy: policySvc, Config: cfgSvc, Records: querySvc, Registry: registry,
	})
	if err != nil {
		return nil, err
	}
	// The data-model hooks are a struct of function fields: every slice fills its
	// own member and the finished set is installed exactly once. A partial
	// install would be a schema change that silently skips the slices which
	// contribute later.
	hooks := viewsSvc.Hooks()
	hooks.ValidateField = linkValidator.ValidateField
	// The relation hooks keep the two sides of a bidirectional relation and the
	// relation edges consistent while the schema changes.
	linkHooks := link.NewMirrorHooks()
	hooks.FieldCreated = linkHooks.FieldCreated
	hooks.FieldDeleting = linkHooks.FieldDeleting
	hooks.FieldRestored = linkHooks.FieldRestored
	hooks.PurgeRelations = linkHooks.PurgeRelations
	// A deleted field leaves the index in the same transaction and a restored
	// field rebuilds it; chaining keeps the relation hooks in place.
	hooks.FieldDeleting = search.ChainFieldDeleting(hooks.FieldDeleting, searchSvc.FieldDeleting)
	hooks.FieldRestored = search.ChainFieldRestored(hooks.FieldRestored, searchSvc.FieldRestored)
	dataSvc.SetHooks(hooks)
	ident := identity.New(identity.Deps{
		Pool: pool, Audit: auditSvc, Log: log, Clock: clk, IDs: ids, Signer: signer, Apps: dataSvc,
		Limits: limitsAdapter{svc: cfgSvc}, PageLimits: cfgSvc.Limits(),
		GroupGuard: func(ctx context.Context, tenantID, groupID string) error {
			bound, err := policySvc.GroupBound(ctx, tenantID, groupID)
			if err != nil {
				return err
			}
			if bound {
				return policy.GroupBoundError()
			}
			return nil
		},
	})

	// The collaboration channel reuses the record write path (ApplyCell) and
	// the query snapshot entry; it owns only the WebSocket transport and the
	// in-process fan-out. M1 broadcasts in-process only: a multi-instance
	// deployment needs a different Publisher (see docs/api/collab-protocol.md).
	collabSvc = collab.New(collab.Deps{
		Pool: pool, Log: log, Clock: clk, IDs: ids, Config: cfgSvc,
		Tables: dataSvc, Record: recordsSvc, Query: querySvc,
		Auth: ident.Authenticator(), Alert: auditSvc,
	})
	// The channel imports records, so the fan-out is a cycle-bound seam: it is
	// installed after both services exist and Ready below checks it.
	recordsSvc.BindPublisher(collabSvc)
	// The view configuration channel reuses the same connection with its own
	// version space; the two slices only meet here (ticket 12).
	wireViewCollab(viewsSvc, collabSvc)

	// The data in/out slice registers both job handlers itself: the export reads
	// through the same pipeline the record list uses, the import reuses the
	// record write path (BulkCreate/BulkValidate) and owns only the upload
	// transport, the header mapping and the report artifact. The asynchronous
	// audit export is installed on the task framework the same way.
	ioSvc, err := io.New(io.Deps{
		Pool: pool, Log: log, Clock: clk, IDs: ids,
		Records: recordsSvc, Imports: recordsSvc, Query: querySvc, Views: viewsSvc,
		Jobs: jobsSvc, Limits: cfgSvc.Limits(),
		Config: cfgSvc, Audit: auditSvc, Dir: d.ArtifactDir, Registry: registry,
	})
	if err != nil {
		return nil, err
	}
	auditExport := auditSvc.AsyncExport(jobsSvc)

	// The table-level history restore runs on the job framework: the record
	// slice queues the job and the handler below executes it (ticket 08).
	registerRestoreJob(jobsSvc, recordsSvc)

	bus := events.NewBus(pool, log)
	bus.Subscribe(identity.EventAuthChanged, ident.OnEvent)
	bus.Subscribe(identity.EventAuthzChanged, ident.OnEvent)
	bus.Subscribe(policy.EventAuthChanged, policySvc.OnEvent)
	bus.Subscribe(policy.EventAuthzChanged, policySvc.OnEvent)
	bus.Subscribe(configsvc.EventConfigChanged, cfgSvc.OnEvent)
	// Subscribed after the policy service so a revoked grant is already
	// dropped from that cache when the channel re-decides a session.
	bus.Subscribe(identity.EventAuthzChanged, collabSvc.OnEvent)
	bus.Subscribe(identity.EventAuthChanged, collabSvc.OnEvent)

	// The startup self check queues the rebuild of every tenant whose stored
	// model differs from the running one (spec D7.3). It never fails the
	// composition: a rebuild that cannot be queued is logged and alerted by the
	// search slice, and the search of that tenant stays refused.
	if err := searchSvc.StartupCheck(ctx); err != nil {
		log.WarnContext(ctx, "search startup self check failed", "error", err)
	}
	// The start-up gate. Every dependency New cannot see is checked here, once,
	// after the last binding: a graph that would degrade a write path fails
	// while it is built instead of serving a silently partial service.
	if err := recordsSvc.Ready(); err != nil {
		return nil, err
	}

	rt := &Runtime{
		Audit:         auditSvc,
		Config:        cfgSvc,
		Policy:        policySvc,
		Data:          dataSvc,
		Records:       recordsSvc,
		Query:         querySvc,
		Views:         viewsSvc,
		Comments:      commentsSvc,
		Notifications: notificationsSvc,
		Collab:        collabSvc,
		Search:        searchSvc,
		Jobs:          jobsSvc,
		IO:            ioSvc,
		AuditExport:   auditExport,
		Identity:      ident,
		Link:          linkRepair,
		Bus:           bus,
		Authenticator: ident.Authenticator(),
		pool:          pool,
	}
	routes := rt.Routes()
	if err := routes.Validate(); err != nil {
		return nil, fmt.Errorf("app: route table: %w", err)
	}
	rt.Mount = func(v1 chi.Router) { httpx.Mount(v1, routes) }
	return rt, nil
}

// Routes returns the single route table of the service: every slice's routes in
// composition order. The root composition mounts this table and derives the
// server's public-path predicate from it, so no slice can register a route the
// table does not describe and no hand-written whitelist can drift from the
// registrations.
func (r *Runtime) Routes() httpx.Routes {
	if r == nil {
		return nil
	}
	var routes httpx.Routes
	for _, source := range []func() []httpx.Route{
		r.Identity.Routes,
		r.Policy.Routes,
		r.Data.Routes,
		r.Records.Routes,
		r.Query.Routes,
		r.Views.Routes,
		r.Comments.Routes,
		r.Notifications.Routes,
		r.Collab.Routes,
		r.Search.Routes,
		r.Config.Routes,
		r.Audit.Routes,
		r.Jobs.Routes,
		r.IO.Routes,
		r.AuditExport.Routes,
	} {
		routes = append(routes, source()...)
	}
	return routes
}

// PublicPaths reports the requests that must skip bearer authentication. It is
// derived from the route table: the public set is exactly the AuthNone entries,
// the two credential endpoints and the collaboration handshake, which
// authenticates itself so every failure answers 403 without upgrading the
// connection.
func (r *Runtime) PublicPaths() func(*http.Request) bool {
	return r.Routes().PublicPaths()
}

// Start launches every background loop Build created: the event bus, the audit
// consumer, the config reconciler and the job workers. It is the pair of
// Close; the root composition calls it once after Build and no longer starts
// the components one by one.
func (r *Runtime) Start(ctx context.Context) {
	if r == nil {
		return
	}
	if r.Bus != nil {
		r.Bus.Start(ctx)
	}
	if r.Audit != nil {
		r.Audit.Start(ctx)
	}
	if r.Config != nil {
		r.Config.Start(ctx)
	}
	if r.Jobs != nil {
		r.Jobs.Start(ctx)
	}
}

// Close releases everything Build created: the collaboration sessions, the job
// workers, the event bus, the audit consumer and the config cache. Each
// component owns its own shutdown guard, so Close is idempotent and safe on a
// graph that was never started. It never closes the pool, which the caller
// owns.
func (r *Runtime) Close() {
	if r == nil {
		return
	}
	if r.Collab != nil {
		r.Collab.Close()
	}
	if r.Jobs != nil {
		r.Jobs.Close()
	}
	if r.Bus != nil {
		r.Bus.Close()
	}
	if r.Audit != nil {
		r.Audit.Close()
	}
	if r.Config != nil {
		r.Config.Close()
	}
}
