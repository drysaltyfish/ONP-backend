// Package views owns the table views: the persisted configuration (filter,
// sort, group, field list with visibility and width, row height and the
// type-specific sections), the default view every table is created with, the
// CRUD + duplicate surface and the view-scoped record read that reuses the
// query pipeline.
//
// M2 widens the stored types to grid, kanban, calendar, gantt and form. A type
// only selects the configuration rules and the client rendering: the record
// read stays one endpoint, and a grouped view additionally returns the group
// summary the aggregate compiler produces. Ticket 10 adds the restricted
// visibility, the subject whitelist, the view-level binding and the share
// tokens (see sharing.go); the form semantics and the configuration
// collaboration channel belong to later tickets.
//
// See .scratch/m2-presentation/issues/06-view-types.md and spec.md §2.
package views

import (
	"encoding/json"
	"time"

	"github.com/bitnp/onp-backend/internal/query"
)

// Type is the view type. The type selects the configuration rules of a view and
// the rendering of the client; it never selects a read endpoint.
type Type string

// View types of the product (see docs/api/openapi.yaml).
const (
	TypeGrid     Type = "grid"
	TypeKanban   Type = "kanban"
	TypeCalendar Type = "calendar"
	TypeGantt    Type = "gantt"
	TypeForm     Type = "form"
)

// ViewTypes is the whitelist of the type member, in documentation order.
var ViewTypes = []Type{TypeGrid, TypeKanban, TypeCalendar, TypeGantt, TypeForm}

// MaxGroupFields is the number of group dimensions a view may carry. It matches
// the aggregate group cap, so a view group configuration is always expressible
// as one aggregate request.
const MaxGroupFields = 2

// Visibility is who may see a view. A view is created public or personal; the
// restricted visibility is set through the sharing endpoint, which validates
// the subject whitelist it requires (D2.5).
type Visibility string

const (
	// VisibilityPublic is visible to every caller that may read the table.
	VisibilityPublic Visibility = "public"
	// VisibilityPersonal is visible to the creator only. A binding and a stored
	// whitelist never change that.
	VisibilityPersonal Visibility = "personal"
	// VisibilityRestricted is visible to the creator and to the users and groups
	// of its subject whitelist.
	VisibilityRestricted Visibility = "restricted"
)

// DefaultViewName is the name of the grid view created with every table.
const DefaultViewName = "表格"

// CopySuffix is appended to the source name when a view is duplicated.
const CopySuffix = " 副本"

// Row heights of a grid view.
const (
	RowHeightShort  = "short"
	RowHeightMedium = "medium"
	RowHeightTall   = "tall"
)

// Column width bounds, in pixels, of one field entry. A width outside the
// interval is a validation failure rather than a silently clamped value.
const (
	MinColumnWidth = 40
	MaxColumnWidth = 1000
)

// DefaultRowHeight is the row height of the default view and of a
// configuration that does not name one.
const DefaultRowHeight = RowHeightShort

// FieldSetting is one entry of the stored field list: which field the entry
// refers to, whether it is hidden and its column width.
type FieldSetting struct {
	Field  string `json:"field"`
	Hidden bool   `json:"hidden"`
	Width  *int   `json:"width,omitempty"`
}

// Config is the stored JSON configuration of a view. The filter and the sort
// keys use the query vocabulary (query.SortKey); the field list carries the
// view order and the per-field display settings; group, date_field,
// start_field, end_field and form are the type-specific sections.
type Config struct {
	Filter map[string]any  `json:"filter,omitempty"`
	Sort   []query.SortKey `json:"sort,omitempty"`
	// Group is the group dimension list in configuration order (at most
	// MaxGroupFields fields of an enumerable type).
	Group     []string       `json:"group,omitempty"`
	Fields    []FieldSetting `json:"fields,omitempty"`
	RowHeight string         `json:"row_height"`
	// DateField is the date dimension of a calendar view.
	DateField string `json:"date_field,omitempty"`
	// StartField and EndField are the span of a gantt view. The order of the two
	// dates is a rendering concern; the server only checks that both are dates.
	StartField string `json:"start_field,omitempty"`
	EndField   string `json:"end_field,omitempty"`
	// Form is the form configuration of a form view. Ticket 11 owns its
	// semantics; this slice stores it and checks that the fields it names belong
	// to the table.
	Form map[string]any `json:"form,omitempty"`
}

// View is one stored view.
type View struct {
	ID         string     `json:"id"`
	TableID    string     `json:"table_id"`
	Name       string     `json:"name"`
	Type       Type       `json:"type"`
	Visibility Visibility `json:"visibility"`
	CreatedBy  *string    `json:"created_by"`
	Config     Config     `json:"config"`
	Version    int        `json:"version"`
	CreatedAt  time.Time  `json:"created_at"`
	UpdatedAt  time.Time  `json:"updated_at"`
	// Warnings reports the configuration degradations of the read: a member that
	// names a field the table no longer has, or a field that can no longer serve
	// the member it backs (spec D2.9). It is response metadata resolved on read
	// from the stored configuration, never a stored column.
	Warnings []Warning `json:"warnings,omitempty"`

	TenantID  string     `json:"-"`
	DeletedAt *time.Time `json:"-"`
}

// Input is the request body of view creation. Config is decoded member-wise so
// unsupported sections are refused explicitly and a PATCH can replace one
// section at a time.
type Input struct {
	Name       string                     `json:"name"`
	Type       string                     `json:"type"`
	Visibility string                     `json:"visibility"`
	Config     map[string]json.RawMessage `json:"config"`
}

// Patch is the request body of a view update. Name and Version are optional; a
// configuration section that is present replaces the stored one, an absent
// section is untouched.
type Patch struct {
	Name    *string                    `json:"name"`
	Config  map[string]json.RawMessage `json:"config"`
	Version *int                       `json:"version"`
}

// Warning reports one graceful degradation of a view read: a configuration
// member that references a field which no longer exists or can no longer be
// used was ignored. Warnings never block the read and never describe
// permissions.
type Warning struct {
	Field   string `json:"field"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Warning codes of a degraded view configuration.
const (
	// WarningFieldDeleted reports a configuration member that names a field the
	// table no longer has.
	WarningFieldDeleted = "view.field_deleted"
	// WarningConfigDegraded reports a configuration member whose field still
	// exists but can no longer serve it (a group dimension converted to a type
	// that cannot be grouped, a calendar date field converted to text).
	WarningConfigDegraded = "view.config_degraded"
)

// Group is one group of a grouped view read: the outer group dimension of the
// configuration, its value and the number of rows in the group. Key carries
// every dimension when the view groups by two fields, because the outer pair
// alone would not identify the group.
type Group struct {
	FieldID string         `json:"field_id"`
	Value   any            `json:"value"`
	Key     map[string]any `json:"key,omitempty"`
	Count   int64          `json:"count"`
}

// PageParams is the pagination input of a view read.
type PageParams struct {
	Limit  int
	Offset *int
	Cursor string
}
