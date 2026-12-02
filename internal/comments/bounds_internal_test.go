package comments

import (
	"context"
	"strings"
	"testing"

	"github.com/bitnp/onp-backend/internal/notifications"
	"github.com/bitnp/onp-backend/internal/policy"
	"github.com/bitnp/onp-backend/internal/records"
	"github.com/jackc/pgx/v5"
)

// stubRecordReader is the record read seam of the construction case: the
// constructor only stores it, so the methods are never called.
type stubRecordReader struct{}

func (stubRecordReader) GetRecord(context.Context, string, string) (records.Record, error) {
	return records.Record{}, nil
}

// stubNotifier is the mention delivery seam of the construction case.
type stubNotifier struct{}

func (stubNotifier) Deliver(context.Context, pgx.Tx, []notifications.Mention) error {
	return nil
}

// TestNewRequiresEveryConstructorSeam covers the construction contract of
// ticket 39: the policy service, the record read pipeline and the notification
// sink are constructor input with no dependency cycle. A graph that forgets one
// used to start and answer 500 on the first request; it now fails while it is
// assembled, and the error names the missing seam.
func TestNewRequiresEveryConstructorSeam(t *testing.T) {
	complete := func() Deps {
		return Deps{Policy: &policy.Service{}, Records: stubRecordReader{}, Notifications: stubNotifier{}}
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
		{"notifications", func(d *Deps) { d.Notifications = nil }, "notification sink"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deps := complete()
			tc.mutate(&deps)
			_, err := New(deps)
			if err == nil {
				t.Fatalf("comments.New without the %s must fail at construction", tc.name)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("comments.New error = %q, want it to name %q", err, tc.want)
			}
		})
	}
}
