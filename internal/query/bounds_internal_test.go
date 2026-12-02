package query

import (
	"context"
	"strings"
	"testing"

	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/records"
	"github.com/jackc/pgx/v5/pgxpool"
)

// stubReadSeam is the record read seam of the construction case: the
// constructor only stores it, so the methods are never called.
type stubReadSeam struct{}

func (stubReadSeam) ReadScope(context.Context, string) (records.ReadScope, error) {
	return records.ReadScope{}, nil
}

func (stubReadSeam) GetRecordInScope(context.Context, records.ReadScope, string) (records.Record, error) {
	return records.Record{}, nil
}

// stubSearcher is the search seam of the construction case.
type stubSearcher struct{}

func (stubSearcher) Gate(context.Context, string) error { return nil }

func (stubSearcher) QueryTokens(string) []string { return nil }

func (stubSearcher) Fragments(string, []string) []string { return nil }

// TestNewRequiresTheSearchSeam covers the construction contract of ticket 39:
// the search seam has no dependency cycle, so it is required constructor input
// and a graph that forgets it fails while it is assembled, naming the seam,
// instead of answering 500 on the first search.
func TestNewRequiresTheSearchSeam(t *testing.T) {
	deps := Deps{
		Pool: &pgxpool.Pool{}, Records: stubReadSeam{}, Registry: fieldtype.M1(),
		CursorSecret: []byte("01234567890123456789012345678901"),
	}
	if _, err := New(deps); err == nil || !strings.Contains(err.Error(), "search seam") {
		t.Fatalf("query.New without a searcher = %v, want an error naming the search seam", err)
	}
	deps.Searcher = stubSearcher{}
	if _, err := New(deps); err != nil {
		t.Fatalf("a complete Deps must construct: %v", err)
	}
}
