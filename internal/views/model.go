// Package views owns the table views of ticket 09: the persisted grid
// configuration (filter, sort, field list with visibility and width, row
// height), the default view every table is created with, the CRUD + duplicate
// surface and the view-scoped record read that reuses the query pipeline.
//
// M1 only stores grid views with public or personal visibility: kanban,
// calendar, gantt and form views, the restricted visibility, the group
// configuration and the form/sharing endpoints are rejected instead of being
// accepted silently.
//
// See .scratch/m1-core/issues/09-grid-views.md and spec.md §7.
package views

import (
	"encoding/json"
	"time"

	"github.com/bitnp/onp-backend/internal/query"
)

// Type is the view type. M1 only stores grid views; the other M1-rejected
// types are declared so the API can name what it refused.
type Type string

// View types of the product (see docs/api/openapi.yaml). Only TypeGrid is
// accepted by M1.
const (
	TypeGrid     Type = "grid"
	TypeKanban   Type = "kanban"
	TypeCalendar Type = "calendar"
	TypeGantt    Type = "gantt"
	TypeForm     Type = "form"
)

// Visibility is who may see a view. M1 supports public and personal only.
type Visibility string

const (
	// VisibilityPublic is visible to every caller that may read the table.
	VisibilityPublic Visibility = "public"
	// VisibilityPersonal is visible to the creator only.
	VisibilityPersonal Visibility = "personal"
	// VisibilityRestricted is M2 (view sharing) and always rejected.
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
// view order and the per-field display settings.
type Config struct {
	Filter    map[string]any  `json:"filter,omitempty"`
	Sort      []query.SortKey `json:"sort,omitempty"`
	Fields    []FieldSetting  `json:"fields,omitempty"`
	RowHeight string          `json:"row_height"`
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
// member that references a field which no longer exists was ignored. Warnings
// never block the read and never describe permissions.
type Warning struct {
	Field   string `json:"field"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// PageParams is the pagination input of a view read.
type PageParams struct {
	Limit  int
	Offset *int
	Cursor string
}
