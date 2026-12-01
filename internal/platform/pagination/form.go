package pagination

// Form is the pagination input of a list service: the resolved shape of one
// request in the form the service consumes it. Every service takes this type
// and nothing else, so a slice cannot grow a fifth copy of the same three
// fields (audit, comments, notifications and views each had one before).
//
// The members an entry sets are the members its resource supports: the offset
// entry always resolves a non-nil Offset, the keyset entry always sets Keyset,
// and the both-form entry keeps an absent offset apart from ?offset=0. A nil
// Offset stays on the keyset first page; a pointer to zero is an offset window
// like any other (ADR-0007).
type Form struct {
	Limit int
	// Offset is the requested offset window start. nil means the request
	// carried no offset at all, which only a both-form resource can read as
	// "start on the keyset first page".
	Offset *int
	Cursor string
	// Keyset reports that the resolved form is the cursor walk: the resource
	// pages by keyset, so it has no total to report. An offset resource never
	// sets it, a keyset resource always does, and a both-form resource sets it
	// unless the request named an offset window — a both-form request carrying
	// neither parameter stays on its keyset first page (ADR-0007).
	Keyset bool
}

// Form renders the offset entry as the service input. The offset is always
// present: the entry already refused a cursor, so the request is an offset
// window even when it did not name one.
func (o OffsetRequest) Form() Form {
	offset := o.Offset
	return Form{Limit: o.Limit, Offset: &offset}
}

// Form renders the keyset entry as the service input.
func (k KeysetRequest) Form() Form {
	return Form{Limit: k.Limit, Cursor: k.Cursor, Keyset: true}
}

// Form renders the both-form entry as the service input. The absent-offset
// distinction is carried through OffsetPointer, so the service sees the same
// nil versus zero the request expressed. A request that named no offset window
// — neither parameter, or a cursor — is the keyset walk, including its first
// page: that is how a both-form resource reports total only when asked to page
// by offset.
func (b Both) Form() Form {
	offset := b.OffsetPointer()
	return Form{Limit: b.Limit, Offset: offset, Cursor: b.Cursor, Keyset: offset == nil}
}

// OffsetValue reports the offset window start, treating an absent offset as the
// first page. A service that must tell an absent offset from ?offset=0 reads
// Offset itself.
func (f Form) OffsetValue() int {
	if f.Offset == nil {
		return 0
	}
	return *f.Offset
}
