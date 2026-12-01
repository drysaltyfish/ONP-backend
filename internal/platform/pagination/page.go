package pagination

// Page is the list envelope every paginated resource shares. Offset-paged
// lists report Total, keyset-paged lists report NextCursor. The constructors
// below are the only supported way to build one, so a response cannot claim a
// page shape the resource does not implement.
type Page[T any] struct {
	Items      []T    `json:"items"`
	Total      *int   `json:"total,omitempty"`
	NextCursor string `json:"next_cursor,omitempty"`
}

// NewOffsetPage builds an offset page. Total is always reported: the caller
// already counted the rows to page through them.
func NewOffsetPage[T any](items []T, total int) Page[T] {
	return Page[T]{Items: items, Total: &total}
}

// NewBothPage builds the page of a resource that serves both forms. The
// members the service filled decide the shape: a keyset page reports only
// NextCursor, while an offset page reports Total and may also carry
// NextCursor. That hand-over — an offset first page that returns next_cursor
// as well, so a client can continue with the cursor walk — is the contract
// clients already rely on, so the constructor keeps both members as given.
func NewBothPage[T any](items []T, total *int, next string) Page[T] {
	return Page[T]{Items: items, Total: total, NextCursor: next}
}

// NewItemsPage builds the envelope of a list that has never reported a total
// or a cursor. Only Items is set, so the JSON keeps exactly the shape those
// resources already returned; a total must not appear just because the
// response type changed.
func NewItemsPage[T any](items []T) Page[T] {
	return Page[T]{Items: items}
}

// Slice builds the offset page of an already loaded list: the window is clamped
// to the list bounds, so an offset past the end is an empty page rather than an
// error, and the total is the whole list. It is the in-memory counterpart of
// the offset entry and replaces the per-slice min clamps (data and policy each
// had their own copy).
//
// A loaded list is offset-paged (ADR-0007): a keyset resource pages in the
// store, so a keyset Form never reaches here.
func Slice[T any](items []T, f Form) Page[T] {
	start := min(max(f.OffsetValue(), 0), len(items))
	end := min(start+f.Limit, len(items))
	return NewOffsetPage(items[start:end], len(items))
}

// NewKeysetPage builds a keyset page. The cursor is reported only while
// another page exists, so a client never chases a cursor that returns nothing.
// Total is never reported: counting the remaining rows would turn every page
// into a full scan.
func NewKeysetPage[T any](items []T, next string, hasNext bool) Page[T] {
	if !hasNext {
		next = ""
	}
	return Page[T]{Items: items, NextCursor: next}
}
