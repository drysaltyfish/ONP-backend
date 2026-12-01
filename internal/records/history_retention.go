package records

import (
	"context"
	"net/http"
	"time"

	"github.com/bitnp/onp-backend/internal/configsvc"
	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/errs"
)

// DefaultHistoryRetentionDays is the operation retention of a tenant that did
// not override history.retention_days.
const DefaultHistoryRetentionDays = 180

// HistoryWindow is the retained interval of one table's operation log: the
// oldest instant and sequence a restore can still reach. It is the answer to
// "how far back can this table go", which the restore path reports instead of
// pretending an unreachable point is available.
type HistoryWindow struct {
	RetentionDays int       `json:"retention_days"`
	Cutoff        time.Time `json:"cutoff"`
	EarliestAt    time.Time `json:"earliest_restorable_at"`
	EarliestSeq   int64     `json:"earliest_restorable_seq"`
}

// historyRetentionDays is the effective history.retention_days of a tenant.
func (s *Service) historyRetentionDays(tenantID string) int {
	if s.limits() == nil {
		return DefaultHistoryRetentionDays
	}
	days := s.limits().Limit(tenantID, configsvc.KeyHistoryRetentionDays)
	if days <= 0 {
		return DefaultHistoryRetentionDays
	}
	return int(days)
}

// historyCutoff is the oldest instant the history endpoints still answer. The
// retention window is a policy, not only a cleanup schedule: an operation older
// than the window is out of the history even before the daily purge removes it,
// so a read and a restore never disagree about what is retained.
func (s *Service) historyCutoff(tenantID string) time.Time {
	return s.now().AddDate(0, 0, -s.historyRetentionDays(tenantID))
}

// HistoryWindow resolves the retention window of one table. The caller must be
// able to read the table; an empty log reports the cutoff as the earliest
// instant and sequence zero.
func (s *Service) HistoryWindow(ctx context.Context, tableID string) (HistoryWindow, error) {
	scope, err := s.ReadScope(ctx, tableID)
	if err != nil {
		return HistoryWindow{}, err
	}
	return s.historyWindowOf(ctx, scope.Table.TenantID, scope.Table.ID)
}

// historyWindowOf resolves the retained window of one already authorized table.
// The restore path (ticket 08) authorizes with record:update or table:manage, so
// it cannot go through HistoryWindow, which demands record:read.
func (s *Service) historyWindowOf(ctx context.Context, tenantID, tableID string) (HistoryWindow, error) {
	window := HistoryWindow{
		RetentionDays: s.historyRetentionDays(tenantID),
		Cutoff:        s.historyCutoff(tenantID),
	}
	var (
		oldestSeq *int64
		oldestAt  *time.Time
	)
	scanErr := s.pool.QueryRow(ctx,
		"SELECT min(seq), min(created_at) FROM operations WHERE table_id=$1 AND created_at >= $2",
		tableID, window.Cutoff).Scan(&oldestSeq, &oldestAt)
	if _, err := db.One("operation", window, scanErr); err != nil {
		return HistoryWindow{}, err
	}
	window.EarliestAt = window.Cutoff
	if oldestAt != nil {
		window.EarliestAt = oldestAt.UTC()
	}
	if oldestSeq != nil {
		window.EarliestSeq = *oldestSeq
	}
	return window, nil
}

// RestorableAt reports the retention window when a restore target is still
// inside it, and the 422 validation.history_unavailable of the specification
// when it is not. The restore path calls it before replaying anything.
func (s *Service) RestorableAt(ctx context.Context, tableID string, at time.Time) (HistoryWindow, error) {
	window, err := s.HistoryWindow(ctx, tableID)
	if err != nil {
		return HistoryWindow{}, err
	}
	if at.Before(window.EarliestAt) {
		return window, errHistoryUnavailable(window)
	}
	return window, nil
}

// errHistoryUnavailable rejects a target older than the retained window and
// names the earliest point that is still available.
func errHistoryUnavailable(window HistoryWindow) *errs.Error {
	e := errs.New("validation.history_unavailable", http.StatusUnprocessableEntity,
		"the requested point is older than the retained operation window")
	e.Details = map[string]any{
		"earliest_restorable_at":  window.EarliestAt,
		"earliest_restorable_seq": window.EarliestSeq,
		"retention_days":          window.RetentionDays,
	}
	return e
}
