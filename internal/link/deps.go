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
	// Registry is the field type registry; it defaults to fieldtype.Default().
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

// registryOf returns the configured registry or the process one.
func (d Deps) registryOf() *fieldtype.Registry {
	if d.Registry != nil {
		return d.Registry
	}
	return fieldtype.Default()
}
