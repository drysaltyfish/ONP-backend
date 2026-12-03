package views

import (
	"context"
	"strings"
	"testing"

	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/policy"
	"github.com/bitnp/onp-backend/internal/query"
	"github.com/bitnp/onp-backend/internal/records"
)

// stubRecordReader is the record read pipeline of the construction case: the
// constructor only stores it, so the methods are never called.
type stubRecordReader struct{}

func (stubRecordReader) PrepareScope(context.Context, string) (records.ReadScope, error) {
	return records.ReadScope{}, nil
}

func (stubRecordReader) PageInScope(context.Context, records.ReadScope, query.Request) (query.Page, error) {
	return query.Page{}, nil
}

func (stubRecordReader) Aggregate(context.Context, string, query.AggregateRequest) (query.AggregateResult, error) {
	return query.AggregateResult{}, nil
}

// TestNewRequiresEveryConstructorSeam covers the construction contract of
// ticket 39: the policy service, the record read pipeline and the field type
// registry are constructor input with no dependency cycle. A graph that
// forgets one used to start and answer 500 on the first request; it now fails
// while it is assembled, and the error names the missing seam.
func TestNewRequiresEveryConstructorSeam(t *testing.T) {
	complete := func() Deps {
		return Deps{Policy: &policy.Service{}, Records: stubRecordReader{}, Registry: fieldtype.M1()}
	}
	if _, err := New(complete()); err != nil {
		t.Fatalf("a complete Deps must construct: %v", err)
	}
	for _, tc := range []struct {
		name   string
		mutate func(*Deps)
		want   string
	}{
		{"policy", func(d *Deps) { d.Policy = nil }, "policy service"},
		{"records", func(d *Deps) { d.Records = nil }, "record read pipeline"},
		{"registry", func(d *Deps) { d.Registry = nil }, "field type registry"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deps := complete()
			tc.mutate(&deps)
			_, err := New(deps)
			if err == nil {
				t.Fatalf("views.New without the %s must fail at construction", tc.name)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("views.New error = %q, want it to name %q", err, tc.want)
			}
		})
	}
}
