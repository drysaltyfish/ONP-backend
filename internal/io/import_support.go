package io

import (
	"context"
	"strings"
	"time"

	"github.com/bitnp/onp-backend/internal/configsvc"
	"github.com/bitnp/onp-backend/internal/platform/jobs"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
)

// Filesystem failures of this slice are returned as they are: the HTTP edge and
// the job error both classify an untyped error as internal.error, and the
// errs.Internal whitelist of docs/agents/persistence.md §3 has no room for a
// second classifier. The one filesystem failure with its own code is a staged
// upload that disappeared (errFileMissing).

// Defaults of the import path when the configuration service is absent.
const (
	// DefaultImportFileBytes is the documented default of
	// limit.import_file_bytes: 50 MiB.
	DefaultImportFileBytes = 50 * 1024 * 1024
	// DefaultImportRows is the documented default of limit.import_rows.
	DefaultImportRows = 100_000
	// ProtocolMaxUploadBytes is the request-body cap of the upload route. It is
	// the protocol ceiling of a single request, not the tenant limit: the handler
	// enforces limit.import_file_bytes on top of it, so the 413 an oversized file
	// gets is the tenant limit and not the transport one.
	ProtocolMaxUploadBytes = 1024 * 1024 * 1024
	// stagingTTL is how long a staged upload may sit before an opportunistic
	// sweep removes it. A job that never runs (cancelled while pending, or a
	// process that died after staging) would otherwise leak the bytes.
	stagingTTL = 24 * time.Hour
)

// importLimits is the effective limits provider, or nil when the slice was
// built without a configuration service.
func (s *Service) importLimits() *configsvc.Limits {
	if s.config == nil {
		return nil
	}
	return s.config.Limits()
}

// importFileBytes is the effective limit.import_file_bytes of one tenant.
func (s *Service) importFileBytes(tenantID string) int64 {
	if l := s.importLimits(); l != nil {
		if value := l.Limit(tenantID, configsvc.KeyImportFileBytes); value > 0 {
			return value
		}
	}
	return DefaultImportFileBytes
}

// importRows is the effective limit.import_rows of one tenant.
func (s *Service) importRows(tenantID string) int64 {
	if l := s.importLimits(); l != nil {
		if value := l.Limit(tenantID, configsvc.KeyImportRows); value > 0 {
			return value
		}
	}
	return DefaultImportRows
}

// now is the injected clock in UTC.
func (s *Service) now() time.Time { return s.clock.Now().UTC() }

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
