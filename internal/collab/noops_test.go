package collab_test

import (
	"context"
	"errors"
	"time"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/jobs"
	"github.com/bitnp/onp-backend/internal/records"
)

// The acyclic record and query seams of the hand-assembled collaboration
// graph are explicit no-ops (ticket 08): the harness exercises neither
// relation derivation, nor the job framework, nor the search index, nor a
// full-table search. Leaving a seam nil would make the record or query service
// refuse construction (ticket 39), so each one is a named stand-in instead.
type collabNoRelations struct{}

func (collabNoRelations) Prepare(context.Context, data.Table, []data.Field) (records.RelationMaintenance, error) {
	return nil, nil
}

type collabNoJobs struct{}

func (collabNoJobs) Submit(context.Context, jobs.SubmitInput) (jobs.Job, error) {
	return jobs.Job{}, errors.New("collab harness: no job framework")
}

type collabNoSearcher struct{}

func (collabNoSearcher) Gate(context.Context, string) error { return nil }

func (collabNoSearcher) QueryTokens(string) []string { return nil }

func (collabNoSearcher) Fragments(string, []string) []string { return nil }

type collabNoSearch struct{}

func (collabNoSearch) IndexRecord(context.Context, db.Querier, string, string, []data.Field, map[string]any, time.Time) error {
	return nil
}

func (collabNoSearch) DropRecord(context.Context, db.Querier, string, string) error { return nil }

type collabNoValidator struct{}

func (collabNoValidator) Prepare(context.Context, data.Table, []data.Field) (records.FieldValueCheck, error) {
	return nil, nil
}
