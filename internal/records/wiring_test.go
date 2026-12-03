package records_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/jobs"
	"github.com/bitnp/onp-backend/internal/policy"
	"github.com/bitnp/onp-backend/internal/records"
	"github.com/jackc/pgx/v5/pgxpool"
)

// This file covers the composition contract of the record service (ticket 08):
// every seam a write path needs is constructor input, and the two true cycles
// are bound after New and verified by the startup gate. A missing seam is a
// construction error, not a service that silently stops deriving relation
// values, maintaining the index or queueing restores.

type wiringTables struct{}

func (wiringTables) LockTable(context.Context, db.Querier, string, string) (data.Table, error) {
	return data.Table{}, nil
}

func (wiringTables) FieldsForTable(context.Context, db.Querier, string) ([]data.Field, error) {
	return nil, nil
}

type wiringRelations struct{}

func (wiringRelations) Prepare(context.Context, data.Table, []data.Field) (records.RelationMaintenance, error) {
	return nil, nil
}

type wiringJobs struct{}

func (wiringJobs) Submit(context.Context, jobs.SubmitInput) (jobs.Job, error) {
	return jobs.Job{}, nil
}

type wiringSearch struct{}

func (wiringSearch) IndexRecord(context.Context, db.Querier, string, string, []data.Field, map[string]any, time.Time) error {
	return nil
}

func (wiringSearch) DropRecord(context.Context, db.Querier, string, string) error { return nil }

type wiringValidator struct{}

func (wiringValidator) Prepare(context.Context, data.Table, []data.Field) (records.FieldValueCheck, error) {
	return nil, nil
}

type wiringRowScope struct{}

func (wiringRowScope) RowScopeClause(context.Context, records.ReadScope, int) (records.ScopeClause, error) {
	return records.ScopeClause{}, nil
}

// wiringDeps is the smallest complete construction input: every required seam
// is present with an explicit stand-in, so a case can remove exactly one and
// attribute the failure.
func wiringDeps() records.Deps {
	return records.Deps{
		Pool: &pgxpool.Pool{}, Tables: wiringTables{}, Policy: &policy.Service{},
		Registry:  fieldtype.M1(),
		Relations: wiringRelations{}, Jobs: wiringJobs{}, Search: wiringSearch{},
	}
}

// TestNewRejectsAMissingAcyclicSeam: the three seams with no dependency cycle
// (relation maintenance, job framework, search index) are constructor input.
// Omitting one used to leave a nil interface that the write path read as "this
// slice does not exist yet"; it must now fail while the graph is built.
func TestNewRejectsAMissingAcyclicSeam(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*records.Deps)
	}{
		{"relations", func(d *records.Deps) { d.Relations = nil }},
		{"jobs", func(d *records.Deps) { d.Jobs = nil }},
		{"search", func(d *records.Deps) { d.Search = nil }},
		{"tables", func(d *records.Deps) { d.Tables = nil }},
		{"policy", func(d *records.Deps) { d.Policy = nil }},
		{"registry", func(d *records.Deps) { d.Registry = nil }},
		{"pool", func(d *records.Deps) { d.Pool = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deps := wiringDeps()
			tc.mutate(&deps)
			if _, err := newRecordsService(deps); err == nil {
				t.Fatalf("records.New without %s must fail at construction", tc.name)
			}
		})
	}
}

// TestReadyRejectsUnboundCycleSeams: the collaboration channel, link's value
// validator and the query slice's row predicate compiler all import this
// package, so they cannot be constructor input. They are bound after New, and
// Ready is the start-up gate the composition root calls: a graph that never
// binds them fails before it serves, instead of degrading the first write (or,
// for the compiler, reading rows the caller's row predicate hides).
func TestReadyRejectsUnboundCycleSeams(t *testing.T) {
	svc, err := newRecordsService(wiringDeps())
	if err != nil {
		t.Fatalf("records.New: %v", err)
	}
	err = svc.Ready()
	if err == nil {
		t.Fatal("a service without a publisher must fail the start-up gate")
	}
	if !strings.Contains(err.Error(), "publisher") {
		t.Fatalf("Ready = %v, want it to name the missing publisher", err)
	}
	svc.BindPublisher(records.NopPublisher{})
	if err := svc.Ready(); err == nil {
		t.Fatal("a service without a field value validator must fail the start-up gate")
	}
	svc.BindFieldValidator(wiringValidator{})
	err = svc.Ready()
	if err == nil {
		t.Fatal("a service without a row scope compiler must fail the start-up gate")
	}
	if !strings.Contains(err.Error(), "row scope compiler") {
		t.Fatalf("Ready = %v, want it to name the missing row scope compiler", err)
	}
	svc.BindRowScopeCompiler(wiringRowScope{})
	if err := svc.Ready(); err != nil {
		t.Fatalf("Ready after all bindings = %v, want nil", err)
	}
}
