package collab

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/platform/httpx"
	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/gorilla/websocket"
)

// closeReason is the terminal frame a session delivers before closing.
type closeReason struct {
	code    int
	reason  string
	errCode string
	message string
}

// session is one authenticated WebSocket connection of one table.
type session struct {
	svc      *Service
	id       string
	conn     *websocket.Conn
	tenantID string
	userID   string
	tableID  string

	// ctx carries the handshake identity but not the HTTP request context,
	// which is cancelled as soon as the handler returns.
	ctx    context.Context
	cancel context.CancelFunc

	limits  Limits
	inbound *tokenBucket
	cursors *cursorThrottle
	out     *sendQueue

	helloSeq int64
	// lastSeq is the last operation sequence delivered to this connection. It
	// is diagnostic only (the client drives catch-up); the hub keeps delivery
	// ordered, so it never goes backwards.
	lastSeq   atomic.Int64
	helloed   atomic.Bool
	presence  atomic.Value // string
	done      chan struct{}
	closeCh   chan closeReason
	closeOnce sync.Once
	closing   atomic.Bool
}

func newSession(svc *Service, conn *websocket.Conn, table data.Table, principal sessionPrincipal, helloSeq int64, limits Limits) *session {
	ctx, cancel := context.WithCancel(context.Background())
	ctx = reqctx.WithTenantID(ctx, principal.TenantID)
	ctx = reqctx.WithUserID(ctx, principal.UserID)
	ctx = reqctx.WithScopes(ctx, principal.Scopes)
	ctx = reqctx.WithAuthEpoch(ctx, principal.AuthEpoch)
	if principal.RequestID != "" {
		ctx = reqctx.WithRequestID(ctx, principal.RequestID)
	}
	now := func() time.Time { return svc.clock.Now() }
	s := &session{
		svc: svc, id: svc.ids.New(), conn: conn,
		tenantID: principal.TenantID, userID: principal.UserID, tableID: table.ID,
		ctx: ctx, cancel: cancel, limits: limits,
		inbound:  newTokenBucket(limits.InboundPerSecond, now),
		cursors:  newCursorThrottle(DefaultCursorPerSecond, DefaultCursorCellInterval, now),
		out:      newSendQueue(limits.QueueMessages, limits.QueueBytes),
		helloSeq: helloSeq,
		done:     make(chan struct{}),
		closeCh:  make(chan closeReason, 1),
	}
	s.presence.Store("active")
	return s
}

// sessionPrincipal is the authenticated identity of a handshake.
type sessionPrincipal struct {
	UserID    string
	TenantID  string
	Scopes    []string
	AuthEpoch int64
	RequestID string
}

// presenceState reports the transient presence of this session.
func (s *session) presenceState() string {
	state, _ := s.presence.Load().(string)
	if state == "" {
		return "active"
	}
	return state
}

func (s *session) setPresence(state string) { s.presence.Store(state) }

// run starts the writer, runs the read loop and shuts the session down.
func (s *session) run() {
	go s.writeLoop()
	cr := s.readLoop()
	if cr != nil {
		s.requestClose(*cr)
		select {
		case <-s.done:
		case <-time.After(3 * time.Second):
			s.shutdown()
		}
		return
	}
	s.shutdown()
}

// pushFrame queues one business frame. A full queue reports queueOverflow so
// the caller can close the connection; business frames are never dropped.
func (s *session) pushFrame(data []byte) queueResult {
	return s.out.push(outFrame{data: data})
}

// pushTransient queues presence/cursor: droppable under backpressure.
func (s *session) pushTransient(data []byte) queueResult {
	return s.out.push(outFrame{data: data, transient: true})
}

// enqueue encodes and queues one business frame, closing the connection on
// overflow. It reports whether the frame was accepted so a caller that feeds
// a connection in a loop (the snapshot sender) can stop instead of pouring the
// rest into a queue that already closed it.
func (s *session) enqueue(v any) bool {
	data, err := encode(v)
	if err != nil {
		s.svc.log.ErrorContext(s.ctx, "collab frame encode failed", "error", err)
		return false
	}
	if s.pushFrame(data) == queueOverflow {
		s.onOverflow()
		return false
	}
	return true
}

// sendError queues one error frame without closing the connection.
func (s *session) sendError(code, message, id string, details map[string]any) {
	s.enqueue(errorFrame{Type: FrameError, Code: code, Message: message, ID: id, Details: details})
}

// requestClose asks the writer to deliver a terminal frame and close.
func (s *session) requestClose(c closeReason) {
	if s.closing.Swap(true) {
		// A later reason must not overwrite the first one (the writer flushes
		// exactly one terminal frame).
		return
	}
	select {
	case s.closeCh <- c:
	default:
	}
}

// failAndClose is requestClose with the explicit error code/message pair of the
// terminal error frame.
func (s *session) failAndClose(closeCode int, reason, code, message string) {
	s.requestClose(closeReason{code: closeCode, reason: reason, errCode: code, message: message})
}

// closeWith closes the session and waits briefly for the writer to finish.
func (s *session) closeWith(closeCode int, reason, code, message string) {
	s.failAndClose(closeCode, reason, code, message)
	select {
	case <-s.done:
	case <-time.After(2 * time.Second):
		s.shutdown()
	}
}

// reportDrops records transient frames dropped under backpressure when the
// connection ends, so the counter reaches the alert source instead of
// disappearing with the session.
func (s *session) reportDrops() {
	dropped, overflows := s.out.stats()
	if dropped == 0 && overflows == 0 {
		return
	}
	s.svc.log.WarnContext(s.ctx, "collab session ended with a backlog",
		"table_id", s.tableID, "session_id", s.id, "dropped", dropped, "overflows", overflows,
		"last_seq", s.lastSeq.Load())
	s.svc.alert.Emit(s.ctx, ports.AlertEvent{
		TenantID: s.tenantID, Level: "warn", Source: "collab.backpressure",
		Summary: "a collaboration connection dropped transient frames",
		Context: map[string]any{
			"table_id": s.tableID, "session_id": s.id, "dropped": dropped,
			"overflows": overflows, "last_seq": s.lastSeq.Load(),
		},
	})
}

// onOverflow records a backpressure event and closes the connection with 1013.
func (s *session) onOverflow() {
	dropped, overflows := s.out.stats()
	s.svc.log.WarnContext(s.ctx, "collab outbound queue overflow",
		"table_id", s.tableID, "dropped", dropped, "overflows", overflows)
	s.svc.alert.Emit(s.ctx, ports.AlertEvent{
		TenantID: s.tenantID, Level: "error", Source: "collab.backpressure",
		Summary: "a collaboration subscriber could not keep up and was disconnected",
		Context: map[string]any{"table_id": s.tableID, "session_id": s.id, "dropped": dropped},
	})
	s.requestClose(closeReason{
		code: CloseTryAgain, reason: reasonBackpressure, errCode: CodeBackpressure,
		message: "the outbound queue is full; reconnect and resume from your last sequence",
	})
}

// shutdown closes the transport, the queue and the session context exactly
// once.
func (s *session) shutdown() {
	s.closeOnce.Do(func() {
		close(s.done)
		s.out.close()
		_ = s.conn.Close()
		s.cancel()
	})
}

// writeLoop serializes every write of this connection, including heartbeats.
func (s *session) writeLoop() {
	ticker := time.NewTicker(s.svc.heartbeat)
	defer ticker.Stop()
	for {
		select {
		case <-s.done:
			return
		case c := <-s.closeCh:
			s.deliverClose(c)
			return
		case <-s.out.notify:
			for {
				f, ok := s.out.pop()
				if !ok {
					break
				}
				if !s.writeFrame(f) {
					return
				}
			}
		case <-ticker.C:
			if err := s.conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(DefaultWriteWait)); err != nil {
				s.shutdown()
				return
			}
		}
	}
}

// writeFrame writes one queued frame, marking hello as delivered.
func (s *session) writeFrame(f outFrame) bool {
	_ = s.conn.SetWriteDeadline(time.Now().Add(DefaultWriteWait))
	if err := s.conn.WriteMessage(websocket.TextMessage, f.data); err != nil {
		s.shutdown()
		return false
	}
	if f.hello {
		s.helloed.Store(true)
	}
	return true
}

// deliverClose sends the terminal error frame (when one is defined) and the
// close frame, then shuts the session down.
func (s *session) deliverClose(c closeReason) {
	if c.errCode != "" {
		frame, err := encode(errorFrame{Type: FrameError, Code: c.errCode, Message: c.message})
		if err == nil {
			_ = s.conn.SetWriteDeadline(time.Now().Add(DefaultWriteWait))
			_ = s.conn.WriteMessage(websocket.TextMessage, frame)
		}
	}
	_ = s.conn.WriteControl(websocket.CloseMessage,
		websocket.FormatCloseMessage(c.code, c.reason), time.Now().Add(DefaultWriteWait))
	s.shutdown()
}

// readLoop reads frames until the connection ends, applying the message size
// and inbound rate limits. A non-nil result is the terminal close reason.
func (s *session) readLoop() *closeReason {
	// A frame far beyond the limit is refused by the transport outright; a
	// moderate overshoot is read fully so the client gets an explanation.
	s.conn.SetReadLimit(int64(s.limits.MessageBytes*2 + 4096))
	_ = s.conn.SetReadDeadline(time.Now().Add(s.svc.idle))
	s.conn.SetPongHandler(func(string) error {
		return s.conn.SetReadDeadline(time.Now().Add(s.svc.idle))
	})
	s.conn.SetPingHandler(func(data string) error {
		_ = s.conn.WriteControl(websocket.PongMessage, []byte(data), time.Now().Add(DefaultWriteWait))
		return s.conn.SetReadDeadline(time.Now().Add(s.svc.idle))
	})
	for {
		_, payload, err := s.conn.ReadMessage()
		if err != nil {
			var netErr net.Error
			if errors.As(err, &netErr) && netErr.Timeout() {
				return &closeReason{code: CloseGoingAway, reason: reasonIdleTimeout}
			}
			if websocket.IsCloseError(err, CloseNormal, CloseGoingAway) {
				return nil
			}
			if websocket.IsUnexpectedCloseError(err) {
				return nil
			}
			return nil
		}
		_ = s.conn.SetReadDeadline(time.Now().Add(s.svc.idle))
		if len(payload) > s.limits.MessageBytes {
			return &closeReason{
				code: CloseTooLarge, reason: reasonMessageBig, errCode: CodeMessageBytes,
				message: "the message exceeds collab.message_bytes",
			}
		}
		if !s.inbound.allow() {
			return &closeReason{
				code: ClosePolicy, reason: reasonRateExceeded, errCode: CodeRateExceeded,
				message: "the inbound message rate exceeds collab.inbound_per_second",
			}
		}
		s.dispatch(payload)
	}
}

// dispatch parses and routes one inbound frame.
func (s *session) dispatch(payload []byte) {
	defer func() {
		if rec := recover(); rec != nil {
			s.svc.log.ErrorContext(s.ctx, "collab frame handler panic", "panic", rec)
			s.sendError(CodeValidation, "the frame could not be processed", "", nil)
		}
	}()
	var probe struct {
		Type string `json:"type"`
	}
	if err := httpx.DecodeFrame(payload, &probe); err != nil {
		s.sendError(CodeValidation, "a frame must be a JSON object with a type", "", nil)
		return
	}
	switch probe.Type {
	case FrameOp, FrameResume, FramePresence, FrameCursor, FrameTextState:
	default:
		s.sendError(CodeValidation, "unknown frame type", "", map[string]any{"type": probe.Type})
		return
	}
	if !s.helloed.Load() {
		// A client that cannot wait for hello must not act on its own ordering.
		s.svc.log.DebugContext(s.ctx, "ignoring collaborative frame received before hello",
			"table_id", s.tableID, "type", probe.Type)
		return
	}
	switch probe.Type {
	case FrameOp:
		var in opFrame
		if err := httpx.DecodeFrame(payload, &in); err != nil {
			s.sendError(CodeValidation, "invalid op frame", "", nil)
			return
		}
		s.handleOp(in)
	case FrameResume:
		var in resumeFrame
		if err := httpx.DecodeFrame(payload, &in); err != nil {
			s.sendError(CodeValidation, "invalid resume frame", "", nil)
			return
		}
		s.handleResume(in)
	case FramePresence:
		var in presenceFrame
		if err := httpx.DecodeFrame(payload, &in); err != nil {
			s.sendError(CodeValidation, "invalid presence frame", "", nil)
			return
		}
		s.handlePresence(in)
	case FrameCursor:
		var in cursorFrame
		if err := httpx.DecodeFrame(payload, &in); err != nil {
			s.sendError(CodeValidation, "invalid cursor frame", "", nil)
			return
		}
		s.handleCursor(in)
	case FrameTextState:
		var in textStateFrame
		if err := httpx.DecodeFrame(payload, &in); err != nil {
			s.sendError(CodeValidation, "invalid text_state frame", "", nil)
			return
		}
		s.handleTextState(in)
	}
}

// handlePresence updates the transient state; no storage, no audit, no
// sequence number.
func (s *session) handlePresence(in presenceFrame) {
	switch in.State {
	case "active", "away":
	default:
		s.sendError(CodeValidation, "presence state must be active or away", "", map[string]any{"state": in.State})
		return
	}
	s.setPresence(in.State)
}

// handleCursor throttles and forwards one cursor position to the other
// subscribers of the table.
func (s *session) handleCursor(in cursorFrame) {
	if in.RecordID == "" || in.FieldID == "" {
		s.sendError(CodeValidation, "cursor needs record_id and field_id", "", nil)
		return
	}
	if in.Offset == nil {
		s.sendError(CodeValidation, "cursor needs offset", "", nil)
		return
	}
	if !s.cursors.allow(in.RecordID + "|" + in.FieldID) {
		return
	}
	frame, err := encode(cursorOut{
		Type: FrameCursor, UserID: s.userID, RecordID: in.RecordID,
		FieldID: in.FieldID, Offset: *in.Offset,
	})
	if err != nil {
		return
	}
	s.svc.forwardCursor(s, frame)
}
