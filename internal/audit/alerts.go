package audit

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/pagination"
	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Alert sources are registered centrally so slices cannot invent their own.
// The legacy strings already emitted by the runtime/identity slices are kept
// as aliases until they are migrated.
const (
	SourceUnclassified     = "unclassified"
	SourceInternal500      = "internal.error"
	SourceDBWrite          = "db.write_failed"
	SourceMigration        = "migration"
	SourceConfigNotify     = "config.notify_failed"
	SourceAuthzCache       = "authz.cache_rebuild_failed"
	SourceCollabQueue      = "collab.pending_overflow"
	SourceRecordsBroadcast = "records.broadcast"
	SourceAuditCleanup     = "audit.cleanup_failed"
	SourceAuditWrite       = "audit.write_failed"
	// SourceLinkRepair reports relation snapshots the daily task had to rewrite
	// because they disagreed with the edge table (ticket 02).
	SourceLinkRepair = "link.repair"
)

var alertSources = map[string]struct{}{
	SourceUnclassified:     {},
	SourceInternal500:      {},
	SourceDBWrite:          {},
	SourceMigration:        {},
	SourceConfigNotify:     {},
	SourceAuthzCache:       {},
	SourceCollabQueue:      {},
	SourceRecordsBroadcast: {},
	SourceAuditCleanup:     {},
	SourceAuditWrite:       {},
	SourceLinkRepair:       {},
}

// KnownAlertSources lists every registered source deterministically.
func KnownAlertSources() []string {
	out := make([]string, 0, len(alertSources))
	for source := range alertSources {
		out = append(out, source)
	}
	sort.Strings(out)
	return out
}

// ValidAlertSource reports whether a source is registered.
func ValidAlertSource(source string) bool {
	_, ok := alertSources[source]
	return ok
}

func normalizeLevel(level string) string {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "warning", "error", "critical":
		return strings.ToLower(strings.TrimSpace(level))
	default:
		return "error"
	}
}

func alertFingerprint(level, source, summary string) string {
	sum := sha256.Sum256([]byte(level + "\x00" + source + "\x00" + summary))
	return hex.EncodeToString(sum[:])[:32]
}

func alertWindowStart(at time.Time) time.Time {
	return at.UTC().Truncate(AlertWindow)
}

type alertItem struct {
	ev ports.AlertEvent
	at time.Time
}

type alertKey struct {
	tenantKey   string
	fingerprint string
	windowStart time.Time
}

type alertGroup struct {
	tenantID    string
	level       string
	source      string
	fingerprint string
	summary     string
	context     map[string]any
	windowStart time.Time
	count       int
	first       time.Time
	last        time.Time
}

// Emit implements ports.AlertSink. It never blocks: a full queue drops the
// event and counts it.
func (s *Service) Emit(ctx context.Context, ev ports.AlertEvent) {
	if s.closed.Load() {
		s.dropped.Add(1)
		s.log.WarnContext(ctx, "alert dropped: service is closed", "level", ev.Level)
		return
	}
	if !ValidAlertSource(ev.Source) {
		s.log.WarnContext(ctx, "alert source is not registered; using unclassified", "source", ev.Source)
		ev.Source = SourceUnclassified
	}
	ev.Level = normalizeLevel(ev.Level)
	if strings.TrimSpace(ev.Summary) == "" {
		ev.Summary = "unspecified alert"
	}
	select {
	case s.queue <- alertItem{ev: ev, at: s.clock.Now().UTC()}:
	default:
		s.dropped.Add(1)
		s.log.WarnContext(ctx, "alert queue full; dropping alert", "level", ev.Level, "source", ev.Source)
	}
}

// DroppedAlerts reports alerts discarded because the queue was full or the
// service was closed.
func (s *Service) DroppedAlerts() uint64 { return s.dropped.Load() }

// FlushAlerts drains the queue synchronously. It is used by Close and by
// tests that need deterministic persistence.
func (s *Service) FlushAlerts(ctx context.Context) {
	for i := 0; i < maxPurgeBatches; i++ {
		batch := s.drainAlerts(s.alertBatch)
		if len(batch) == 0 {
			return
		}
		s.writeAlerts(ctx, batch)
	}
}

func (s *Service) drainAlerts(max int) []alertItem {
	out := make([]alertItem, 0, max)
	for len(out) < max {
		select {
		case item := <-s.queue:
			out = append(out, item)
		default:
			return out
		}
	}
	return out
}

func (s *Service) consumeAlerts(ctx context.Context) {
	defer s.wg.Done()
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			flushCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			s.FlushAlerts(flushCtx)
			cancel()
			return
		case item := <-s.queue:
			batch := append([]alertItem{item}, s.drainAlerts(s.alertBatch-1)...)
			s.writeAlerts(ctx, batch)
		case <-ticker.C:
			s.FlushAlerts(ctx)
		}
	}
}

func aggregateAlerts(items []alertItem) []alertGroup {
	groups := map[alertKey]*alertGroup{}
	order := make([]alertKey, 0, len(items))
	for _, item := range items {
		ev := item.ev
		key := alertKey{
			tenantKey:   ev.TenantID,
			fingerprint: alertFingerprint(ev.Level, ev.Source, ev.Summary),
			windowStart: alertWindowStart(item.at),
		}
		group, ok := groups[key]
		if !ok {
			group = &alertGroup{
				tenantID: ev.TenantID, level: ev.Level, source: ev.Source,
				fingerprint: key.fingerprint, summary: ev.Summary, context: ev.Context,
				windowStart: key.windowStart, first: item.at, last: item.at,
			}
			groups[key] = group
			order = append(order, key)
		}
		group.count++
		if item.at.Before(group.first) {
			group.first = item.at
		}
		if item.at.After(group.last) {
			group.last = item.at
		}
	}
	out := make([]alertGroup, 0, len(order))
	for _, key := range order {
		out = append(out, *groups[key])
	}
	return out
}

func (s *Service) writeAlerts(ctx context.Context, items []alertItem) {
	if len(items) == 0 {
		return
	}
	if ctx.Err() != nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
	}
	groups := aggregateAlerts(items)
	txErr := db.InTx(ctx, s.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		for _, group := range groups {
			contextJSON := ""
			if group.context != nil {
				if raw, err := json.Marshal(group.context); err == nil {
					contextJSON = string(raw)
				} else {
					contextJSON = `{"error":"context_not_serializable"}`
				}
			}
			var contextArg any
			if contextJSON != "" {
				contextArg = contextJSON
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO alerts
					(id, tenant_id, level, source, fingerprint, summary, context, window_start,
					 event_count, first_seen_at, last_seen_at)
				VALUES ($1, $2, $3, $4, $5, $6, $7::jsonb, $8, $9, $10, $11)
				ON CONFLICT (tenant_key, fingerprint, window_start) DO UPDATE
				   SET event_count = alerts.event_count + EXCLUDED.event_count,
				       first_seen_at = LEAST(alerts.first_seen_at, EXCLUDED.first_seen_at),
				       last_seen_at = GREATEST(alerts.last_seen_at, EXCLUDED.last_seen_at)`,
				s.ids.New(), nullableText(group.tenantID), group.level, group.source,
				group.fingerprint, group.summary, contextArg, group.windowStart,
				group.count, group.first, group.last); err != nil {
				return err
			}
		}
		return nil
	})
	if txErr != nil {
		s.log.ErrorContext(ctx, "alert batch write failed", "alerts", len(items), "error", txErr)
	}
}

// ListAlerts returns one page of aggregated alerts. Like ListAudit it takes the
// resolved pagination form and returns the shared page envelope.
func (s *Service) ListAlerts(ctx context.Context, f AlertFilter, form pagination.Form) (pagination.Page[AlertEntry], error) {
	limit := form.Limit
	if limit <= 0 {
		limit = pagination.DefaultSize
	}
	where, args := alertWhere(f, nil)

	if form.Keyset {
		at, id, err := decodeAuditCursor(s.codec, form.Cursor)
		if err != nil {
			return pagination.Page[AlertEntry]{}, err
		}
		cursorWhere := where
		if !at.IsZero() {
			args = append(args, at, id)
			cursorWhere = fmt.Sprintf("%s AND (last_seen_at, id) < ($%d, $%d)", where, len(args)-1, len(args))
		}
		items, err := queryAlerts(ctx, s.pool, cursorWhere, args, limit+1, 0)
		if err != nil {
			return pagination.Page[AlertEntry]{}, err
		}
		next := ""
		if len(items) > limit {
			last := items[limit-1]
			encoded, err := encodeAuditCursor(s.codec, last.LastSeenAt, last.ID)
			if err != nil {
				return pagination.Page[AlertEntry]{}, err
			}
			next = encoded
			items = items[:limit]
		}
		return pagination.NewKeysetPage(items, next, next != ""), nil
	}

	// Same classification entry as the audit list: one row, db.One.
	var total int
	rowErr := s.pool.QueryRow(ctx, "SELECT count(*) FROM alerts "+where, args...).Scan(&total)
	if _, err := db.One("alert", total, rowErr); err != nil {
		return pagination.Page[AlertEntry]{}, err
	}
	items, err := queryAlerts(ctx, s.pool, where, args, limit, form.OffsetValue())
	if err != nil {
		return pagination.Page[AlertEntry]{}, err
	}
	return pagination.NewOffsetPage(items, total), nil
}

func alertWhere(f AlertFilter, args []any) (string, []any) {
	where := "WHERE 1 = 1"
	if f.TenantID != "" {
		args = append(args, f.TenantID)
		where += fmt.Sprintf(" AND tenant_key = $%d", len(args))
	}
	if f.Level != "" {
		args = append(args, f.Level)
		where += fmt.Sprintf(" AND level = $%d", len(args))
	}
	if f.Source != "" {
		args = append(args, f.Source)
		where += fmt.Sprintf(" AND source = $%d", len(args))
	}
	if f.Acknowledged != nil {
		if *f.Acknowledged {
			where += " AND acknowledged_at IS NOT NULL"
		} else {
			where += " AND acknowledged_at IS NULL"
		}
	}
	if !f.From.IsZero() {
		args = append(args, f.From.UTC())
		where += fmt.Sprintf(" AND last_seen_at >= $%d", len(args))
	}
	if !f.To.IsZero() {
		args = append(args, f.To.UTC())
		where += fmt.Sprintf(" AND last_seen_at <= $%d", len(args))
	}
	return where, args
}

func queryAlerts(ctx context.Context, pool *pgxpool.Pool, where string, args []any, limit, offset int) ([]AlertEntry, error) {
	query := `
		SELECT id, COALESCE(tenant_id, ''), level, source, summary, context,
		       event_count, first_seen_at, last_seen_at, acknowledged_at, COALESCE(acknowledged_by, '')
		  FROM alerts ` + where + `
		 ORDER BY last_seen_at DESC, id DESC
		 LIMIT $` + fmt.Sprint(len(args)+1) + ` OFFSET $` + fmt.Sprint(len(args)+2)
	rows, err := pool.Query(ctx, query, append(args, limit, offset)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items, err := db.Collect(rows, func(row pgx.Rows) (AlertEntry, error) {
		var item AlertEntry
		if err := row.Scan(&item.ID, &item.TenantID, &item.Level, &item.Source,
			&item.Summary, &item.Context, &item.Count, &item.FirstSeenAt,
			&item.LastSeenAt, &item.AcknowledgedAt, &item.AcknowledgedBy); err != nil {
			return AlertEntry{}, err
		}
		item.CreatedAt = item.FirstSeenAt
		item.Acknowledged = item.AcknowledgedAt != nil
		return item, nil
	})
	if err != nil {
		return nil, err
	}
	if items == nil {
		// An empty page stays an empty JSON array, not null.
		items = []AlertEntry{}
	}
	return items, nil
}

// AckAlert acknowledges one alert. Repeated acknowledgements are idempotent
// and keep the first acknowledger.
func (s *Service) AckAlert(ctx context.Context, id string, actor AckActor) error {
	if id == "" {
		return errs.NotFound("alert")
	}
	txErr := db.InTx(ctx, s.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		var tenantKey string
		rowErr := tx.QueryRow(ctx, "SELECT tenant_key FROM alerts WHERE id = $1 FOR UPDATE", id).Scan(&tenantKey)
		if _, err := db.One("alert", tenantKey, rowErr); err != nil {
			return err
		}
		if !actor.Platform && tenantKey != actor.TenantID {
			return errs.NotFound("alert")
		}
		if _, err := tx.Exec(ctx, `
			UPDATE alerts
			   SET acknowledged_at = COALESCE(acknowledged_at, $2),
			       acknowledged_by = COALESCE(acknowledged_by, $3)
			 WHERE id = $1`, id, s.clock.Now().UTC(), nullableText(actor.UserID)); err != nil {
			return err
		}
		return nil
	})
	if _, err := db.One("alert", id, txErr); err != nil {
		return err
	}
	return nil
}
