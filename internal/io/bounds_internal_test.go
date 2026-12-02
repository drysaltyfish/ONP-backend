package io

import (
	"context"
	"strings"
	"testing"

	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/platform/jobs"
)

// stubJobRunner is the task framework of the construction case: the
// constructor registers its handlers on it and never submits.
type stubJobRunner struct{}

func (stubJobRunner) Submit(context.Context, jobs.SubmitInput) (jobs.Job, error) {
	return jobs.Job{}, nil
}

func (stubJobRunner) Get(context.Context, string) (jobs.Job, error) { return jobs.Job{}, nil }

func (stubJobRunner) List(context.Context, jobs.Filter) ([]jobs.Job, int, error) {
	return nil, 0, nil
}

func (stubJobRunner) Register(jobs.Kind, jobs.Handler) {}

func (stubJobRunner) GuardRetry(jobs.Kind, jobs.RetryGuard) {}

// TestNewRequiresEveryConstructorSeam covers the construction contract of
// ticket 39: this slice exists to queue tasks, so the job framework (and the
// registry the header mapping normalizes with) is required input. A graph that
// forgets one used to start and answer 500 on the first request; it now fails
// while it is assembled, and the error names the missing seam.
func TestNewRequiresEveryConstructorSeam(t *testing.T) {
	complete := func() Deps { return Deps{Jobs: stubJobRunner{}, Registry: fieldtype.M1()} }
	if _, err := New(complete()); err != nil {
		t.Fatalf("a complete Deps must construct: %v", err)
	}
	for _, tc := range []struct {
		name   string
		mutate func(*Deps)
		want   string
	}{
		{"jobs", func(d *Deps) { d.Jobs = nil }, "job framework"},
		{"registry", func(d *Deps) { d.Registry = nil }, "field type registry"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deps := complete()
			tc.mutate(&deps)
			_, err := New(deps)
			if err == nil {
				t.Fatalf("io.New without the %s must fail at construction", tc.name)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("io.New error = %q, want it to name %q", err, tc.want)
			}
		})
	}
}
