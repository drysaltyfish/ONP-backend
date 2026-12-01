// Package io owns the data-in path of the service: the CSV import endpoint, the
// staged upload, the dry-run error report and the single-transaction write of a
// confirmed import.
//
// The package is a feature slice. It does not own a record write path: the
// import reuses records.BulkCreate, which applies the same normalizer, unique
// values, row predicate and sequence allocation as every other write. What the
// slice adds is the multipart transport, the header mapping, the row limit, the
// report artifact and the job that makes the import observable.
//
// Inside this package the identifier "io" of a file still names the standard
// library package: a package clause is not a declaration in the file scope.
//
// See .scratch/m2-presentation/issues/14-csv-import.md, spec.md D6.3/D8.5 and
// docs/imports-exports.md.
package io

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/bitnp/onp-backend/internal/configsvc"
	"github.com/bitnp/onp-backend/internal/platform/clock"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/idgen"
	"github.com/bitnp/onp-backend/internal/platform/jobs"
	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/bitnp/onp-backend/internal/records"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Defaults of the import path when the configuration service is absent.
const (
	// DefaultImportFileBytes is the documented default of
	// limit.import_file_bytes: 50 MiB.
	DefaultImportFileBytes = 50 * 1024 * 1024
	// DefaultImportRows is the documented default of limit.import_rows.
	DefaultImportRows = 100_000
	// ProtocolMaxUploadBytes is the request-body cap of the upload route. It is
	// the protocol ceiling of a single request, not the tenant limit: the
	// handler enforces limit.import_file_bytes on top of it, so the 413 an
	// oversized file gets is the tenant's limit and not the transport's.
	ProtocolMaxUploadBytes = 1024 * 1024 * 1024
	// stagingTTL is how long a staged upload may sit before an opportunistic
	// sweep removes it. A job that never runs (cancelled while pending, or a
	// process that died after staging) would otherwise leak the bytes.
	stagingTTL = 24 * time.Hour
)

// Deps is the composition input of the import slice.
type Deps struct {
	Pool  *pgxpool.Pool
	Log   *slog.Logger
	Clock clock.Clock
	IDs   idgen.Generator
	// Jobs is the task framework the import runs on.
	Jobs *jobs.Service
	// Records is the single record write path.
	Records *records.Service
	// Config supplies limit.import_file_bytes and limit.import_rows.
	Config *configsvc.Service
	// Audit receives the import events that have no business transaction to
	// join (submit, fail, cancel and a dry run).
	Audit ports.AuditSink
	// Dir is the artifact root; empty falls back to jobs.ArtifactDir(Dir).
	Dir string
}

// Service is the import slice.
type Service struct {
	pool    *pgxpool.Pool
	log     *slog.Logger
	clock   clock.Clock
	ids     idgen.Generator
	jobs    *jobs.Service
	records *records.Service
	config  *configsvc.Service
	auditor ports.Auditor
	dir     string
}

// New builds the import slice and registers its job handler. Registration
// happens at composition time, before the worker pool starts, so an import
// submitted immediately after Build is claimable.
func New(d Deps) *Service {
	log := d.Log
	if log == nil {
		log = slog.Default()
	}
	s := &Service{
		pool: d.Pool, log: log, clock: clock.Or(d.Clock), ids: idgen.Or(d.IDs),
		jobs: d.Jobs, records: d.Records, config: d.Config,
		auditor: ports.NewAuditor(ports.AuditOr(d.Audit, log), clock.Or(d.Clock), log),
		dir:     jobs.ArtifactDir(d.Dir),
	}
	if d.Jobs != nil {
		d.Jobs.Register(jobs.KindImport, s.runImport)
	}
	return s
}

// limits returns the effective limits provider, or nil when the slice was built
// without a configuration service.
func (s *Service) limits() *configsvc.Limits {
	if s.config == nil {
		return nil
	}
	return s.config.Limits()
}

// importFileBytes is the effective limit.import_file_bytes of one tenant.
func (s *Service) importFileBytes(tenantID string) int64 {
	if l := s.limits(); l != nil {
		if value := l.Limit(tenantID, configsvc.KeyImportFileBytes); value > 0 {
			return value
		}
	}
	return DefaultImportFileBytes
}

// importRows is the effective limit.import_rows of one tenant.
func (s *Service) importRows(tenantID string) int64 {
	if l := s.limits(); l != nil {
		if value := l.Limit(tenantID, configsvc.KeyImportRows); value > 0 {
			return value
		}
	}
	return DefaultImportRows
}

// now is the injected clock in UTC.
func (s *Service) now() time.Time { return s.clock.Now().UTC() }

// tenantOf is the tenant of a request or job context.
func tenantOf(ctx context.Context) string { return reqctx.TenantID(ctx) }

// jobContext rebuilds the request context of a job from the job row: a worker
// has no request, but every authorization decision below needs the tenant and
// the actor that submitted the import.
func jobContext(ctx context.Context, job jobs.Job) context.Context {
	ctx = reqctx.WithTenantID(ctx, job.TenantID)
	if job.CreatedBy != "" {
		ctx = reqctx.WithUserID(ctx, job.CreatedBy)
	}
	return ctx
}

// fileError classifies a filesystem failure. It is the one place of this slice
// that turns an OS error into the API's internal error, the same classification
// the artifact store of the job framework performs: a filesystem failure is not
// a client mistake and has no dedicated code.
func fileError(err error) error { return errs.Internal(err) }

// safeSegment reports whether a server-minted identifier can be a path segment.
// The ids are minted here, so a rejection is a programming error; the check
// exists so no code path can concatenate anything caller-supplied into a path.
func safeSegment(value string) bool {
	if value == "" || value == "." || value == ".." {
		return false
	}
	if strings.ContainsRune(value, 0) {
		return false
	}
	return !strings.ContainsAny(value, "\\/")
}
