package io

import (
	"bytes"
	"context"
	stdio "io"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/records"
)

// pageResult is one page of exported rows plus the position of the next one.
// total is reported by the first page only, which is what the progress shares
// are computed against.
type pageResult struct {
	rows  []records.Record
	next  string
	total *int
}

// pager yields the rows of one export in pages. It is the only place that knows
// whether the rows come from the filter path or from a view.
type pager interface {
	page(ctx context.Context, offset *int, cursor string, limit int) (pageResult, error)
}

// progressFunc reports how far an export got.
type progressFunc func(percent int, phase string) error

// exportReader is the pull side of an export: Read serves the bytes of at most
// one encoded row and fetches the next page only when the current one is
// consumed. The artifact store copies this reader into the file, so a ten
// thousand row export holds one page and one row in memory, not the result.
type exportReader struct {
	ctx    context.Context
	source resolved
	batch  int
	report progressFunc

	encoder   encoder
	buf       bytes.Buffer
	closed    bool
	offset    *int
	cursor    string
	queue     []records.Record
	total     int64
	rows      int64
	started   bool
	exhausted bool
	done      bool
	err       error
}

// newExportReader builds the reader of one resolved export.
func newExportReader(ctx context.Context, source resolved, batch int, report progressFunc) *exportReader {
	zero := 0
	reader := &exportReader{ctx: ctx, source: source, batch: batch, report: report, offset: &zero}
	reader.encoder = newEncoder(source.format, &reader.buf)
	return reader
}

// Read implements io.Reader. It produces bytes until the export is exhausted and
// reports the failure of the underlying page fetch unchanged, so a cancelled
// job stops at the next page boundary.
func (r *exportReader) Read(p []byte) (int, error) {
	n, err := r.read(p)
	if err != nil {
		// The store stops at the first error; the encoder must release its
		// temporary files even when the export never reached the footer.
		r.Close()
	}
	return n, err
}

// Close releases the encoder. It is idempotent and is also called at the end of
// Read, so a caller that only drains the reader leaks nothing.
func (r *exportReader) Close() error {
	if r.closed {
		return nil
	}
	r.closed = true
	r.encoder.close()
	return nil
}

// read is the body of Read without the close bookkeeping.
func (r *exportReader) read(p []byte) (int, error) {
	for {
		if r.buf.Len() > 0 {
			return r.buf.Read(p)
		}
		if r.err != nil {
			return 0, r.err
		}
		if r.done {
			return 0, stdio.EOF
		}
		if err := r.fill(); err != nil {
			r.err = err
			return 0, err
		}
	}
}

// Rows reports how many records the reader wrote. It is only meaningful after
// the reader reached EOF.
func (r *exportReader) Rows() int64 { return r.rows }

// fill advances the reader by exactly one step: the header, one row, the footer
// or the next page.
func (r *exportReader) fill() error {
	switch {
	case !r.started:
		r.started = true
		return r.encoder.header(r.source.columns)
	case len(r.queue) > 0:
		record := r.queue[0]
		r.queue = r.queue[1:]
		if err := r.encoder.row(r.source.columns, record); err != nil {
			return err
		}
		r.rows++
		return r.reportProgress()
	case r.exhausted:
		// The closing bytes are the last thing written; the next Read reports
		// EOF once they are consumed.
		r.done = true
		return r.encoder.footer()
	default:
		return r.fetch()
	}
}

// fetch reads the next page. The offset is only used for the first page, which
// is also the page that reports the total; every later page continues from the
// keyset cursor, so a long export never pays for a deep OFFSET.
func (r *exportReader) fetch() error {
	page, err := r.source.pager.page(r.ctx, r.offset, r.cursor, r.batch)
	if err != nil {
		return err
	}
	r.offset = nil
	r.cursor = page.next
	r.queue = page.rows
	r.exhausted = page.next == ""
	if page.total != nil {
		r.total = int64(*page.total)
	}
	return nil
}

// reportProgress publishes the completion of the export as a whole.
func (r *exportReader) reportProgress() error {
	if r.report == nil || r.total <= 0 || r.rows%progressEvery != 0 {
		return nil
	}
	percent := int(r.rows * 100 / r.total)
	if percent > 99 {
		percent = 99
	}
	return r.report(percent, "exporting")
}

// resolved is one export source: where the rows come from and which columns the
// file declares.
type resolved struct {
	table   data.Table
	format  string
	columns []data.Field
	pager   pager
}
