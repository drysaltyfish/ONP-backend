package fieldtype

// Type identifies one field type. The value is the stable wire identifier of
// the type in the API and in stored field definitions.
type Type string

const (
	Text         Type = "text"
	Number       Type = "number"
	SingleSelect Type = "single_select"
	MultiSelect  Type = "multi_select"
	Date         Type = "date"
	Checkbox     Type = "checkbox"
	User         Type = "user"
	Phone        Type = "phone"
	URL          Type = "url"
	AutoNumber   Type = "auto_number"
	CreatedTime  Type = "created_time"
	CreatedBy    Type = "created_by"
	UpdatedTime  Type = "updated_time"
	UpdatedBy    Type = "updated_by"
	// Link is the single-value relation field ticket 11 registers through the
	// public Register seam. It is not part of m1Types: the process registry gets
	// it during composition, which is what keeps "the fourteen M1 types" and
	// "the types this build knows" separate.
	Link Type = "link"
	// DuplexLink is the multi-value bidirectional relation field of M2 ticket 02.
	// The link slice registers it the same way it registers Link; both sides of
	// a duplex relation keep a mirror field and share the record_links edge table
	// as their source of truth.
	DuplexLink Type = "duplex_link"
	// Lookup is the read-only lookup field of M2 ticket 09. It stores no cell:
	// its value is resolved on read through one relation hop, so the type is
	// server assigned and declares no value index.
	Lookup Type = "lookup"
)

var m1Types = []Type{
	Text, Number, SingleSelect, MultiSelect, Date, Checkbox, User,
	Phone, URL, AutoNumber, CreatedTime, CreatedBy, UpdatedTime, UpdatedBy,
}

var m1Labels = map[Type]string{
	Text:         "文本",
	Number:       "数字",
	SingleSelect: "单选",
	MultiSelect:  "多选",
	Date:         "日期",
	Checkbox:     "复选框",
	User:         "人员",
	Phone:        "电话",
	URL:          "超链接",
	AutoNumber:   "自动编号",
	CreatedTime:  "创建时间",
	CreatedBy:    "创建人",
	UpdatedTime:  "更新时间",
	UpdatedBy:    "更新人",
}

// M1Types returns the fourteen M1 field types in presentation order.
func M1Types() []Type {
	out := make([]Type, len(m1Types))
	copy(out, m1Types)
	return out
}

// ValueKind is the JSON shape of a normalized cell value. Ticket 07 documents
// the transport with it: numbers travel as JSON strings, select fields store
// option IDs and user fields store user IDs.
type ValueKind string

const (
	KindText      ValueKind = "text"
	KindDecimal   ValueKind = "decimal"
	KindOptionID  ValueKind = "option_id"
	KindOptionIDs ValueKind = "option_ids"
	KindDate      ValueKind = "date"
	KindBool      ValueKind = "bool"
	KindUserID    ValueKind = "user_id"
	KindUserIDs   ValueKind = "user_ids"
	KindInteger   ValueKind = "integer"
	KindTimestamp ValueKind = "timestamp"
	// KindLinkID is the stored shape of a link cell: one target record ID.
	KindLinkID ValueKind = "link_id"
	// KindLinkIDs is the stored shape of a duplex relation cell: an ordered, de-
	// duplicated array of target record IDs.
	KindLinkIDs ValueKind = "link_ids"
	// KindLookup is the shape of a lookup cell: nothing is stored, the value is
	// derived from the relation target on every read.
	KindLookup ValueKind = "lookup"
)

// IndexKind is the expression-index strategy of a field type.
type IndexKind string

const (
	// IndexNone means the type is not indexed in M1 (text, phone, url and the
	// server-maintained fields).
	IndexNone IndexKind = "none"
	// IndexBTreeText indexes the canonical text form of the value.
	IndexBTreeText IndexKind = "btree_text"
	// IndexBTreeNumber indexes the numeric cast of the value.
	IndexBTreeNumber IndexKind = "btree_number"
	// IndexBTreeDate indexes the canonical UTC form of the value. Dates are
	// stored as canonical UTC strings, which sort chronologically; a
	// timestamptz cast is not IMMUTABLE and cannot be indexed directly.
	IndexBTreeDate IndexKind = "btree_date"
	// IndexGIN indexes the array/membership value with jsonb_path_ops.
	IndexGIN IndexKind = "gin"
)
