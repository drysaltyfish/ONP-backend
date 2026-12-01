// Package crdt is the character-level collaborative text document of one
// (record, field) cell, built on github.com/reearth/ygo.
//
// One document per cell (spec D5.2) is what makes a text cell merge at the
// same granularity as the operation log, the row predicate and the field
// permission: a record may hold several text fields and they must not share an
// update history. The document is the source of truth of the cell; the rendered
// string is the derived value written back to records.data (spec D5.3).
//
// The package is a thin, allocation-light wrapper: it exposes only the
// operations the collaboration channel needs (apply an update, render, encode a
// state vector, produce the update a peer is missing) and keeps ygo out of the
// rest of the build graph. It holds no I/O and no policy, so it is testable
// without a database.
package crdt

import (
	"errors"
	"fmt"

	ycrdt "github.com/reearth/ygo/crdt"
)

const (
	// rootName is the Y.Text root of every cell document. A document holds
	// exactly one text root; nothing else is stored in it.
	rootName = "text"

	// DefaultCompactUpdates and DefaultCompactBytes are the compaction
	// thresholds of spec D5.3: 200 deltas or 512 KiB of delta bytes.
	DefaultCompactUpdates = 200
	DefaultCompactBytes   = 512 * 1024

	// MaxUpdateBytes bounds one inbound update. The collaboration channel
	// already caps a frame (collab.message_bytes, 64 KiB by default); this is
	// the last guard before a decode allocates.
	MaxUpdateBytes = 8 * 1024 * 1024
)

var (
	// ErrInvalidUpdate reports an update the CRDT decoder rejected. It is a
	// client fault: the frame is answered with a validation error instead of
	// being applied to the document.
	ErrInvalidUpdate = errors.New("crdt: invalid update")
	// ErrUpdateTooLarge reports an update above MaxUpdateBytes.
	ErrUpdateTooLarge = errors.New("crdt: update exceeds the maximum size")
)

// Doc is one Y.Text document. It is not safe for concurrent use; the caller
// serializes the load-apply-write-append sequence of one cell (the
// collaboration channel does that with a per-cell lock).
type Doc struct {
	doc  *ycrdt.Doc
	text *ycrdt.YText
}

// New creates an empty document. A zero clientID generates a random one, which
// is what a server-side document (the one that seeds the text of an existing
// cell) should use; tests pass explicit IDs so a merge is reproducible.
func New(clientID uint64) *Doc {
	var doc *ycrdt.Doc
	if clientID == 0 {
		doc = ycrdt.New()
	} else {
		doc = ycrdt.New(ycrdt.WithClientID(ycrdt.ClientID(clientID)))
	}
	return &Doc{doc: doc, text: doc.GetText(rootName)}
}

// Open rebuilds a document from a state produced by State. An empty state is an
// empty document.
func Open(clientID uint64, state []byte) (*Doc, error) {
	d := New(clientID)
	if len(state) == 0 {
		return d, nil
	}
	if err := d.ApplyUpdate(state); err != nil {
		return nil, fmt.Errorf("crdt: open document: %w", err)
	}
	return d, nil
}

// ApplyUpdate integrates one Yjs V1 update, which may be a client update or a
// whole document state.
func (d *Doc) ApplyUpdate(update []byte) error {
	if len(update) == 0 {
		return nil
	}
	if len(update) > MaxUpdateBytes {
		return ErrUpdateTooLarge
	}
	if err := d.doc.ApplyUpdate(update); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidUpdate, err)
	}
	return nil
}

// Text renders the document as a plain string: the value written back to
// records.data and the value broadcast to the subscribers.
func (d *Doc) Text() string { return d.text.ToString() }

// Len reports the length of the rendered text in UTF-16 code units, which is
// the index unit of Insert and Delete.
func (d *Doc) Len() int { return d.text.Len() }

// State encodes the whole document, compatible with a text_snapshot frame and
// with the persisted text_crdt.state column.
func (d *Doc) State() []byte { return ycrdt.EncodeStateAsUpdateV1(d.doc, nil) }

// StateVector encodes the document state vector, compatible with a text_state
// request.
func (d *Doc) StateVector() []byte { return ycrdt.EncodeStateVectorV1(d.doc) }

// Diff encodes only what a peer at the given state vector is missing. An empty
// state vector asks for the whole document; an empty result means the peer is
// already up to date.
func (d *Doc) Diff(stateVector []byte) ([]byte, error) {
	if len(stateVector) == 0 {
		return d.State(), nil
	}
	sv, err := ycrdt.DecodeStateVectorV1(stateVector)
	if err != nil {
		return nil, fmt.Errorf("%w: state vector: %v", ErrInvalidUpdate, err)
	}
	return ycrdt.EncodeStateAsUpdateV1(d.doc, sv), nil
}

// Pending reports how many update items the document could not integrate yet
// because they depend on content the document does not hold. A non-zero value
// is the "missing baseline" degrade of spec D5.4: those characters are not in
// Text().
func (d *Doc) Pending() int { return d.doc.PendingStats().Items }

// Insert inserts text at a UTF-16 index.
func (d *Doc) Insert(index int, text string) {
	if text == "" {
		return
	}
	d.doc.Transact(func(txn *ycrdt.Transaction) {
		d.text.Insert(txn, index, text, nil)
	})
}

// Append inserts text at the end of the document, which is the common case of a
// typed character.
func (d *Doc) Append(text string) { d.Insert(d.Len(), text) }

// Delete removes length UTF-16 code units at index.
func (d *Doc) Delete(index, length int) {
	if length <= 0 {
		return
	}
	d.doc.Transact(func(txn *ycrdt.Transaction) {
		d.text.Delete(txn, index, length)
	})
}

// Replace rewrites the whole document. It is how a document is seeded from the
// value a non-collaborative write left in records.data, and how it is rebuilt
// when the persisted state can no longer be trusted.
func (d *Doc) Replace(text string) {
	length := d.Len()
	d.doc.Transact(func(txn *ycrdt.Transaction) {
		if length > 0 {
			d.text.Delete(txn, 0, length)
		}
		if text != "" {
			d.text.Insert(txn, 0, text, nil)
		}
	})
}

// ShouldCompact reports whether a delta log of the given row count and byte size
// should be folded into a snapshot (spec D5.3: 200 rows or 512 KiB).
func ShouldCompact(updates int, bytes int64) bool {
	return updates >= DefaultCompactUpdates || bytes >= DefaultCompactBytes
}

// Destroy releases the document. The wrapper is not reusable afterwards.
func (d *Doc) Destroy() {
	if d.doc != nil {
		d.doc.Destroy()
	}
}
