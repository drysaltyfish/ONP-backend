// Package data owns the data-model management surface: applications, data
// tables and the fourteen M1 field types, including soft deletion, restore,
// expression indexes and the unique-value helper table (see
// .scratch/m1-core/issues/06-data-model.md and docs/api/openapi.yaml).
//
// The package exposes a Service with public methods (used by the REST handlers
// of this package and by later slices through interfaces) plus Mount, which
// registers the /v1 routes on the shared chi router. Structurally it also owns
// the records table because ticket 06 must physically archive, convert and
// backfill cell values; ticket 07 extends the write path over the same table.
package data

import (
	"encoding/json"
	"time"

	"github.com/bitnp/onp-backend/internal/fieldtype"
)

// App is one tenant-owned application.
type App struct {
	ID          string     `json:"id"`
	TenantID    string     `json:"tenant_id"`
	Name        string     `json:"name"`
	Description *string    `json:"description"`
	CreatedAt   time.Time  `json:"created_at"`
	DeletedAt   *time.Time `json:"deleted_at"`

	UpdatedAt time.Time `json:"-"`
}

// Table is one data table of an application. FieldCount counts the active
// client-writable fields (the system fields created with the table do not
// count) and RecordCount the active records.
type Table struct {
	ID            string     `json:"id"`
	AppID         string     `json:"app_id"`
	Name          string     `json:"name"`
	Seq           int64      `json:"seq"`
	FieldCount    int        `json:"field_count"`
	RecordCount   int64      `json:"record_count"`
	TenantID      string     `json:"-"`
	AutoNumberSeq int64      `json:"-"`
	CreatedAt     time.Time  `json:"-"`
	UpdatedAt     time.Time  `json:"-"`
	DeletedAt     *time.Time `json:"-"`
}

// Field is one column definition.
type Field struct {
	ID          string             `json:"id"`
	TableID     string             `json:"table_id"`
	Name        string             `json:"name"`
	Type        fieldtype.Type     `json:"type"`
	Description *string            `json:"description"`
	IsPrimary   bool               `json:"is_primary"`
	Position    int                `json:"position"`
	Required    bool               `json:"required"`
	Unique      bool               `json:"unique"`
	Options     []fieldtype.Option `json:"options"`
	Property    map[string]any     `json:"property"`

	TenantID  string    `json:"-"`
	System    bool      `json:"-"`
	CreatedAt time.Time `json:"-"`
	UpdatedAt time.Time `json:"-"`
}

// PrimaryOption reports whether the field is the index column.
func (f Field) PrimaryOption() bool { return f.IsPrimary }

// ValueContext returns the normalization context of the field.
func (f Field) ValueContext() fieldtype.ValueContext {
	return fieldtype.ValueContext{Property: f.Property, Options: f.Options}
}

// AppInput is the request body of app creation.
type AppInput struct {
	Name        string  `json:"name"`
	Description *string `json:"description"`
}

// AppPatch is the request body of app updates. An absent member is untouched,
// an explicit null clears the description.
type AppPatch struct {
	Name        NullableString `json:"name"`
	Description NullableString `json:"description"`
}

// TableInput is the request body of table creation. Fields are validated,
// normalized and indexed exactly like POST /tables/{id}/fields.
type TableInput struct {
	Name   string       `json:"name"`
	Fields []FieldInput `json:"fields"`
}

// TablePatch is the request body of table updates.
type TablePatch struct {
	Name NullableString `json:"name"`
}

// FieldInput is the request body of field creation.
type FieldInput struct {
	Name        string             `json:"name"`
	Type        fieldtype.Type     `json:"type"`
	Description *string            `json:"description"`
	Required    bool               `json:"required"`
	Unique      bool               `json:"unique"`
	Options     []fieldtype.Option `json:"options"`
	Property    map[string]any     `json:"property"`
}

// FieldPatch is the request body of field updates. Type converts the stored
// values; Property replaces the whole property object.
type FieldPatch struct {
	Name        NullableString      `json:"name"`
	Description NullableString      `json:"description"`
	Type        *fieldtype.Type     `json:"type"`
	Required    *bool               `json:"required"`
	Unique      *bool               `json:"unique"`
	Options     *[]fieldtype.Option `json:"options"`
	Property    json.RawMessage     `json:"property"`
}

// ReorderInput is the request body of field reordering: the complete
// permutation of the active field IDs.
type ReorderInput struct {
	FieldIDs []string `json:"field_ids"`
}

// NullableString distinguishes an absent patch member from an explicit null.
type NullableString struct {
	Set   bool
	Value *string
}

// UnmarshalJSON records presence and the decoded value.
func (n *NullableString) UnmarshalJSON(raw []byte) error {
	n.Set = true
	if string(raw) == "null" {
		n.Value = nil
		return nil
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return err
	}
	n.Value = &value
	return nil
}

// Get returns the value and whether it is present and non-null.
func (n NullableString) Get() (string, bool) {
	if n.Value == nil {
		return "", false
	}
	return *n.Value, true
}

// The names of the objects every application and table is created with.
const (
	// DefaultTableName is the data table created with an application.
	DefaultTableName = "数据表"
	// PrimaryFieldName is the index column created with every table.
	PrimaryFieldName = "标题"
	// RestoreWindow is how long a soft-deleted resource can be restored.
	RestoreWindow = 30 * 24 * time.Hour
	// MaxNameLength bounds app, table and field names.
	MaxNameLength = 100
	// MaxDescriptionLength bounds app and field descriptions.
	MaxDescriptionLength = 1000
	// maxConversionIDs caps the record IDs reported by a failed conversion.
	maxConversionIDs = 10
)

// systemFieldNames are the display names of the server-maintained fields.
var systemFieldNames = []struct {
	Type fieldtype.Type
	Name string
}{
	{fieldtype.CreatedTime, "创建时间"},
	{fieldtype.CreatedBy, "创建人"},
	{fieldtype.UpdatedTime, "更新时间"},
	{fieldtype.UpdatedBy, "更新人"},
}
