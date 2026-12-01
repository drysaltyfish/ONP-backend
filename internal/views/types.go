package views

import (
	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/platform/errs"
)

// This file holds the type-specific half of the view configuration: the
// per-type rules of spec D2.1/D2.2.
//
// The group dimension rule is not repeated here: validateGroup asks
// query.GroupableType, the one source the aggregate and the grouped read use,
// so a view can never store a dimension the read path refuses (F-VEW-003). The
// save path only adds the section diagnostic ("config.group"), which the read
// path cannot name.

// selectField reports whether a field type is a select type, the group
// dimension a kanban board needs.
func selectField(t fieldtype.Type) bool {
	return t == fieldtype.SingleSelect || t == fieldtype.MultiSelect
}

// fieldRef is one type-specific configuration member that names a field of the
// expected type.
type fieldRef struct {
	member  string
	fieldID string
	want    fieldtype.Type
}

// typeFieldRefs lists the type-specific field members of a configuration. The
// form section is not a single field and is validated separately.
func typeFieldRefs(viewType Type, cfg Config) []fieldRef {
	switch viewType {
	case TypeCalendar:
		return []fieldRef{{member: "config.date_field", fieldID: cfg.DateField, want: fieldtype.Date}}
	case TypeGantt:
		return []fieldRef{
			{member: "config.start_field", fieldID: cfg.StartField, want: fieldtype.Date},
			{member: "config.end_field", fieldID: cfg.EndField, want: fieldtype.Date},
		}
	default:
		return nil
	}
}

// validateTypeConfig applies the per-type configuration rules of D2.2 on top of
// the generic validation. A violation names the configuration section so the
// client can repair the exact member.
func validateTypeConfig(byID map[string]data.Field, viewType Type, cfg Config) error {
	switch viewType {
	case TypeKanban:
		// A board is one column per select value, so it needs exactly one select
		// group dimension.
		if len(cfg.Group) != 1 {
			return errSection("config.group", "a kanban view needs exactly one group field")
		}
		if field, known := byID[cfg.Group[0]]; known && !selectField(field.Type) {
			return errSection("config.group", "a kanban group field must be a single or multi select")
		}
	case TypeCalendar:
		if cfg.DateField == "" {
			return errSection("config.date_field", "a calendar view needs a date field")
		}
		if err := requireField(byID, "config.date_field", cfg.DateField, fieldtype.Date); err != nil {
			return err
		}
	case TypeGantt:
		if cfg.StartField == "" {
			return errSection("config.start_field", "a gantt view needs a start field")
		}
		if cfg.EndField == "" {
			return errSection("config.end_field", "a gantt view needs an end field")
		}
		if cfg.StartField == cfg.EndField {
			return errSection("config.end_field", "a gantt view needs two different date fields")
		}
		if err := requireField(byID, "config.start_field", cfg.StartField, fieldtype.Date); err != nil {
			return err
		}
		if err := requireField(byID, "config.end_field", cfg.EndField, fieldtype.Date); err != nil {
			return err
		}
	case TypeForm:
		// M2 stores and validates the form configuration (ticket 11); the public
		// submission endpoint belongs to M3.
		if cfg.Form == nil {
			return errSection("config.form", "a form view needs a form configuration")
		}
	default:
		// A form configuration is the configuration of a form view: storing one
		// on another type would be a section no renderer ever reads (D2.8).
		if cfg.Form != nil {
			return errSection("config.form", "only a form view carries a form configuration")
		}
	}
	return nil
}

// requireField checks one type-specific member: the field must be an active
// field of the table and of the expected type.
func requireField(byID map[string]data.Field, member, fieldID string, want fieldtype.Type) error {
	field, ok := byID[fieldID]
	if !ok {
		return errInvalidField(member, fieldID, "field is not an active field of the table")
	}
	if field.Type != want {
		return errSection(member, "the field must be a "+string(want)+" field")
	}
	return nil
}

// errSection is the 422 of a configuration the type cannot use. The diagnostic
// names the section (config.group, config.date_field, ...) so a client knows
// which member to repair.
func errSection(member, reason string) *errs.Error {
	return errValidation(reason, []map[string]any{errFieldDiagnostic(member, reason)})
}
