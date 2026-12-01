package collab

import (
	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/query"
	"github.com/jackc/pgx/v5"
)

// handleResume answers a catch-up request: the operations after "since" when
// the cursor is inside the catch-up window, otherwise snapshot_required plus a
// chunked snapshot. Neither path writes anything.
//
// The catch-up window is the operation log that is still retained (the daily
// history.retention_days purge removes what is not) narrowed by
// collab.resume_max_ops. The two concepts are separate on purpose: retention is
// how far back history and restore reach, resume_max_ops is how much the channel
// replays before a client resynchronises from a snapshot.
func (s *session) handleResume(in resumeFrame) {
	since := int64(0)
	if in.Since != nil {
		since = *in.Since
	}
	if since < 0 {
		s.sendError(CodeValidation, "since must not be negative", "", nil)
		return
	}
	table, err := s.svc.data.GetTable(s.ctx, s.tableID)
	if err != nil {
		s.sendOpError("", err)
		return
	}
	current := table.Seq
	if since > current {
		s.sendError(CodeValidation, "since is ahead of the current table sequence", "",
			map[string]any{"since": since, "seq": current})
		return
	}
	if since == current {
		s.enqueue(opsFrame{Type: FrameOps, Ops: []any{}, HasMore: false})
		return
	}
	oldest, err := s.svc.store.firstRetainedSeq(s.ctx, s.tableID)
	if err != nil {
		s.sendError("internal.error", "internal server error", "", nil)
		return
	}
	if oldest <= 0 {
		// Nothing is retained: the only honest answer is a snapshot.
		oldest = current + 1
	}
	if byCount := current - s.limits.ResumeMaxOps + 1; byCount > oldest {
		oldest = byCount
	}
	if since+1 < oldest {
		s.sendSnapshot(since, oldest)
		return
	}
	s.sendIncremental(since, current)
}

// sendIncremental delivers the retained operations in chunks of at most 500.
func (s *session) sendIncremental(since, current int64) {
	cursor := since
	for cursor < current {
		limit := resumeChunkOps
		if remaining := current - cursor; remaining < int64(limit) {
			limit = int(remaining)
		}
		ops, err := s.svc.store.opsSince(s.ctx, s.tableID, cursor, limit)
		if err != nil {
			s.sendError("internal.error", "internal server error", "", nil)
			return
		}
		if len(ops) == 0 {
			// A gap in the retained log: tell the client the window is gone
			// instead of claiming the catch-up is complete.
			s.sendSnapshot(cursor, cursor+1)
			return
		}
		frames := make([]any, 0, len(ops))
		for _, op := range ops {
			frames = append(frames, frameOfStored(op))
		}
		cursor = ops[len(ops)-1].Seq
		hasMore := cursor < current
		s.enqueue(opsFrame{Type: FrameOps, Ops: frames, HasMore: hasMore})
		if !hasMore {
			return
		}
	}
}

// sendSnapshot tells the client its cursor left the window and sends the
// records in chunks read from one REPEATABLE READ snapshot: the sequence and
// the rows describe the same instant, so a concurrent write can neither leak
// into the snapshot nor move its baseline.
func (s *session) sendSnapshot(since, oldest int64) {
	if !s.enqueue(snapshotRequiredFrame{Type: FrameSnapshotRequired, Since: since, OldestSeq: oldest}) {
		return
	}
	table, err := s.svc.data.GetTable(s.ctx, s.tableID)
	if err != nil {
		s.sendOpError("", err)
		return
	}
	// The read scope is resolved once, before the snapshot transaction opens: it
	// reads the table, its fields and the caller's grants, and doing that inside
	// the transaction would take a second pool connection per page.
	scope, err := s.svc.query.PrepareSnapshot(s.ctx, table)
	if err != nil {
		s.sendOpError("", err)
		return
	}
	txErr := db.InTx(s.ctx, s.svc.pool, pgx.TxOptions{
		IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly,
	}, func(tx pgx.Tx) error {
		chunk := s.limits.SnapshotChunkRecords
		if chunk < 1 {
			chunk = DefaultSnapshotChunkRecords
		}
		offset := 0
		total := -1
		index := 0
		for {
			req := query.Request{Limit: chunk, Offset: &offset}
			page, err := s.svc.query.SnapshotPage(s.ctx, tx, scope, req)
			if err != nil {
				s.svc.log.ErrorContext(s.ctx, "collab snapshot page failed",
					"table_id", s.tableID, "offset", offset, "error", err)
				return err
			}
			if total < 0 {
				if page.Total != nil {
					total = *page.Total
				} else {
					total = len(page.Items)
				}
			}
			index++
			totalChunks := (total + chunk - 1) / chunk
			if totalChunks < 1 {
				totalChunks = 1
			}
			if !s.enqueue(snapshotFrame{
				Type: FrameSnapshot, Records: page.Items, Seq: page.Seq,
				Chunk: index, TotalChunks: totalChunks,
			}) {
				// The connection is full and is being closed with 1013: the
				// client reconnects and resumes from its cursor. Feeding the rest
				// of the snapshot would only alert once per remaining chunk.
				return nil
			}
			offset += len(page.Items)
			if len(page.Items) < chunk || offset >= total {
				break
			}
		}
		return nil
	})
	if txErr != nil {
		if typed, ok := errs.As(txErr); ok {
			s.sendError(typed.Code, typed.Message, "", typed.Details)
			return
		}
		s.sendError("internal.error", "internal server error", "", nil)
	}
}
