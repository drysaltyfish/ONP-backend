package collab

import (
	"sync"
)

// queueResult is the outcome of one non-blocking enqueue.
type queueResult int

const (
	// queueOK means the frame was queued.
	queueOK queueResult = iota
	// queueDropped means a transient frame (presence/cursor) was dropped
	// because the queue was full. Business frames are never dropped this way.
	queueDropped
	// queueOverflow means a business frame did not fit: the connection must be
	// closed with 1013 so the client reconnects and resumes.
	queueOverflow
)

// outFrame is one encoded frame waiting for the session writer.
type outFrame struct {
	data      []byte
	transient bool
	hello     bool
}

// sendQueue is the bounded per-connection outbound queue. It is independent of
// the read loop so a slow consumer never blocks the writer of another
// connection (ticket 10: "每条连接有独立发送协程与队列").
type sendQueue struct {
	mu          sync.Mutex
	items       []outFrame
	bytes       int
	maxMessages int
	maxBytes    int
	notify      chan struct{}
	dropped     int64
	overflows   int64
	closed      bool
}

func newSendQueue(maxMessages, maxBytes int) *sendQueue {
	if maxMessages < 1 {
		maxMessages = 1
	}
	if maxBytes < 1 {
		maxBytes = 1
	}
	return &sendQueue{
		items:       make([]outFrame, 0, minInt(maxMessages, 64)),
		maxMessages: maxMessages,
		maxBytes:    maxBytes,
		notify:      make(chan struct{}, 1),
	}
}

// push enqueues one frame without blocking. A transient frame that does not
// fit is dropped and counted; a business frame that does not fit reports
// queueOverflow so the caller can close the connection.
func (q *sendQueue) push(f outFrame) queueResult {
	q.mu.Lock()
	if q.closed {
		// A closing session is not a broadcast failure: its client reconnects
		// and resumes, so the committed operation is still recoverable.
		q.dropped++
		q.mu.Unlock()
		return queueDropped
	}
	if len(q.items) >= q.maxMessages || q.bytes+len(f.data) > q.maxBytes {
		if f.transient {
			q.dropped++
			q.mu.Unlock()
			return queueDropped
		}
		q.overflows++
		q.mu.Unlock()
		return queueOverflow
	}
	q.items = append(q.items, f)
	q.bytes += len(f.data)
	q.mu.Unlock()
	select {
	case q.notify <- struct{}{}:
	default:
	}
	return queueOK
}

// pop removes the oldest frame. It reports false when the queue is empty.
func (q *sendQueue) pop() (outFrame, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.items) == 0 {
		return outFrame{}, false
	}
	f := q.items[0]
	q.items = q.items[1:]
	q.bytes -= len(f.data)
	return f, true
}

// len reports the number of queued frames.
func (q *sendQueue) len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.items)
}

// close drops every pending frame and refuses new ones.
func (q *sendQueue) close() {
	q.mu.Lock()
	q.closed = true
	q.items = nil
	q.bytes = 0
	q.mu.Unlock()
}

// stats reports the dropped and overflowed counters.
func (q *sendQueue) stats() (dropped, overflows int64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.dropped, q.overflows
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
