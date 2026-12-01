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

// NewItemsPage builds the envelope of a list that has never reported a total
// or a cursor. Only Items is set, so the JSON keeps exactly the shape those
// resources already returned; a total must not appear just because the
// response type changed.
func NewItemsPage[T any](items []T) Page[T] {
	return Page[T]{Items: items}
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
