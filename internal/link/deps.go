package link

import (
	"context"

	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/idgen"
	"github.com/bitnp/onp-backend/internal/records"
)

// TargetResolver resolves the caller's read context of one table. The record
// service implements it, so the link slice never re-implements authorization.
type TargetResolver interface {
	ReadScope(ctx context.Context, tableID string) (records.ReadScope, error)
}

// Deps is the composition input of the link slice.
type Deps struct {
	// Registry is the field type registry. It is required: the relation value
	// shapes are read from the same declarations the data layer normalizes
	// with, so there is no process-wide fallback (ticket 06).
	Registry *fieldtype.Registry
	// Targets resolves the target table read scope (row predicate and readable
	// fields) of the calling user. *records.Service implements it.
	Targets TargetResolver
	// Querier reads the target tables and records of a read summary. Production
	// passes the pool; tests pass a counted wrapper to prove the summary is
	// grouped instead of issued per record.
	Querier db.Querier
	// IDs mints the edge rows the write path appends (ticket 02). It defaults to
	// the process ULID generator.
	IDs idgen.Generator
}

// registryOf returns the configured registry, or panics during composition
// when the caller forgot it.
func (d Deps) registryOf() *fieldtype.Registry { return fieldtype.Require(d.Registry) }
