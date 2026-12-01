package views

import (
	"context"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/httpx"
	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/bitnp/onp-backend/internal/policy"
	"github.com/jackc/pgx/v5"
)

// The form surface of a view (ticket 11, D2.8). A form is one view type, so
// form_id == view_id and the configuration lives in views.config.form: the
// ordered field list with required flags, hints and hidden flags, plus the
// submission limits (once per identity, total cap, time window).
//
// M2 owns the configuration only: the public submission endpoint stays a
// documented M3 operation and is not mounted here. The configuration is the
// payload of the view configuration channel (ticket 12), which is why every
// write goes through the ordinary view update path: one transaction, the same
// version lock and the view.update audit row.
//
// The stored section keeps the shape the client sent where it can: a field
// entry may be the bare field id (the shorthand ticket 06 stored) or the full
// object, and the endpoint renders the canonical object form of both.

// form section members.
const (
	formMemberTitle       = "title"
	formMemberDescription = "description"
	formMemberFields      = "fields"
	formMemberSubmitLimit = "submit_limit"
)

// form submit_limit members.
const (
	formLimitOncePerIdentity = "once_per_identity"
	formLimitTotal           = "total"
	formLimitOpensAt         = "opens_at"
	formLimitClosesAt        = "closes_at"
)

// MaxFormHintLength bounds the hint rendered under one form input.
const MaxFormHintLength = 500

// FormField is one entry of the form field list: which field the form asks
// for, whether it must be filled in, the hint under the input, whether the
// field is hidden on the form and its position in the form order.
type FormField struct {
	FieldID  string `json:"field_id"`
	Required bool   `json:"required"`
	Hint     string `json:"hint,omitempty"`
	Hidden   bool   `json:"hidden"`
	Position int    `json:"position"`
}

// FormSubmitLimit is the submission constraint of a form: at most one
// submission per identity, a total submission cap and a submission window. A
// zero value leaves the form unlimited, which is the default of every form.
type FormSubmitLimit struct {
	OncePerIdentity bool       `json:"once_per_identity"`
	Total           *int       `json:"total"`
	OpensAt         *time.Time `json:"opens_at"`
	ClosesAt        *time.Time `json:"closes_at"`
}

// FormConfig is the form configuration of one view: the response body of the
// form endpoints and the payload of the configuration channel. Warnings report
// a stored entry whose field was deleted or can no longer be required; they
// never block the read.
type FormConfig struct {
	Title       string          `json:"title,omitempty"`
	Description string          `json:"description,omitempty"`
	Fields      []FormField     `json:"fields"`
	SubmitLimit FormSubmitLimit `json:"submit_limit"`
	Warnings    []Warning       `json:"warnings,omitempty"`
}

// FormConfigInput is the request body of the form update. The endpoint owns
// the whole form section, so an absent member is reset to its default instead
// of being kept (the section semantics of every PATCH). Version carries the
// optimistic lock of the view.
type FormConfigInput struct {
	Title       string           `json:"title"`
	Description string           `json:"description"`
	Fields      []FormFieldInput `json:"fields"`
	SubmitLimit *FormLimitInput  `json:"submit_limit"`
	Version     *int             `json:"version"`
}

// FormFieldInput is one requested entry of the form field list. Position is
// optional: an absent one keeps the array order.
type FormFieldInput struct {
	FieldID  string `json:"field_id"`
	Required bool   `json:"required"`
	Hint     string `json:"hint"`
	Hidden   bool   `json:"hidden"`
	Position *int   `json:"position"`
}

// FormLimitInput is the requested submission constraint. The two timestamps are
// decoded as strings so a malformed one is a 422 that names the member instead
// of a body decoding failure.
type FormLimitInput struct {
	OncePerIdentity bool    `json:"once_per_identity"`
	Total           *int    `json:"total"`
	OpensAt         *string `json:"opens_at"`
	ClosesAt        *string `json:"closes_at"`
}

// formEntry is one decoded entry of the stored field list. hasPosition records
// whether the client named a position: an absent one keeps the array order, a
// named one orders the form.
type formEntry struct {
	fieldID     string
	required    bool
	hint        string
	hidden      bool
	position    int
	hasPosition bool
}

// FormConfig returns the form configuration of one view. A view without a
// stored form section answers with the empty shape and the default limits (an
// empty field list, no submission constraint) instead of a 404.
func (s *Service) FormConfig(ctx context.Context, viewID string) (FormConfig, error) {
	sub, err := s.subject(ctx)
	if err != nil {
		return FormConfig{}, err
	}
	located, err := s.load(ctx, sub.TenantID, viewID)
	if err != nil {
		return FormConfig{}, err
	}
	if err := s.checkView(ctx, sub, located, policy.PermViewRead); err != nil {
		return FormConfig{}, err
	}
	if err := requireVisible(located, sub); err != nil {
		return FormConfig{}, err
	}
	return formConfigOf(located.view.Config.Form, located.fields, s.registry), nil
}

// UpdateFormConfig replaces the form section of one view. The request is the
// whole section, so the write follows the section semantics of PATCH: one
// transaction, the same version lock (409 view.version_conflict), one version
// bump and the view.update audit row. Only a form view carries a form
// configuration; every other type answers 422 (D2.8).
func (s *Service) UpdateFormConfig(ctx context.Context, viewID string, in FormConfigInput) (FormConfig, error) {
	sub, err := s.subject(ctx)
	if err != nil {
		return FormConfig{}, err
	}
	located, err := s.load(ctx, sub.TenantID, viewID)
	if err != nil {
		return FormConfig{}, err
	}
	if err := s.checkView(ctx, sub, located, policy.PermViewManage); err != nil {
		return FormConfig{}, err
	}
	if err := requireVisible(located, sub); err != nil {
		return FormConfig{}, err
	}

	var updated viewContext
	txErr := db.InTx(ctx, s.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		tableRow, tableErr := lockTable(ctx, tx, sub.TenantID, located.table.ID)
		if _, err := db.One("view", tableRow, tableErr); err != nil {
			return err
		}
		row, rowErr := viewByIDForUpdate(ctx, tx, sub.TenantID, viewID)
		current, err := db.One("view", row, rowErr)
		if err != nil {
			return err
		}
		if in.Version != nil && *in.Version != current.Version {
			return errVersionConflict(current.Version, *in.Version)
		}
		listed, listErr := fieldsByTable(ctx, tx, current.TableID)
		fields, err := db.One("field", listed, listErr)
		if err != nil {
			return err
		}
		// The form write is a view configuration change, so its audit row needs
		// the same two sides as the view PATCH (F-VEW-007).
		beforeName, beforeVersion := current.Name, current.Version
		beforeSections, err := configSections(current.Config)
		if err != nil {
			return err
		}
		merged := current.Config
		merged.Form = formSectionOf(in)
		cfg, err := validateConfig(fields, current.Type, merged, s.registry)
		if err != nil {
			return err
		}
		afterSections, err := configSections(cfg)
		if err != nil {
			return err
		}
		beforeConfig, afterConfig := diffConfigSections(beforeSections, afterSections)
		current.Config = cfg
		current.Version++
		current.UpdatedAt = s.now()
		if err := updateViewRow(ctx, tx, current); err != nil {
			return err
		}
		if err := s.auditor.Record(ctx, tx, ports.AuditEvent{
			TenantID: current.TenantID, Action: "view.update", ResourceType: "view", ResourceID: current.ID,
			Before: viewAuditState(current.TableID, beforeName, beforeVersion, beforeConfig),
			After:  viewAuditState(current.TableID, current.Name, current.Version, afterConfig),
		}); err != nil {
			return err
		}
		updated = viewContext{view: current, table: located.table, fields: fields, subjects: located.subjects}
		return nil
	})
	if _, err := db.One("form", FormConfig{}, txErr); err != nil {
		return FormConfig{}, err
	}
	// The form section is a configuration section of the view: a committed write
	// publishes the same view_op as a configuration PATCH (ticket 12, D2.9).
	s.publishView(ctx, s.viewEvent(EventViewOp, updated, reqctx.UserID(ctx)))
	return formConfigOf(updated.view.Config.Form, updated.fields, s.registry), nil
}

// formSectionOf renders one requested configuration back into the stored form
// section. The members are stored in the shape the endpoint documents: the
// field list as objects and the limit as one object; an empty limit is stored
// as no limit at all.
func formSectionOf(in FormConfigInput) map[string]any {
	entries := make([]any, 0, len(in.Fields))
	for i, field := range in.Fields {
		position := i
		if field.Position != nil {
			position = *field.Position
		}
		entry := map[string]any{
			"field_id": field.FieldID,
			"required": field.Required,
			"hidden":   field.Hidden,
			"position": position,
		}
		if field.Hint != "" {
			entry["hint"] = field.Hint
		}
		entries = append(entries, entry)
	}
	section := map[string]any{"fields": entries}
	if in.Title != "" {
		section[formMemberTitle] = in.Title
	}
	if in.Description != "" {
		section[formMemberDescription] = in.Description
	}
	if in.SubmitLimit != nil {
		section[formMemberSubmitLimit] = map[string]any{
			formLimitOncePerIdentity: in.SubmitLimit.OncePerIdentity,
			formLimitTotal:           optionalInt(in.SubmitLimit.Total),
			formLimitOpensAt:         optionalText(in.SubmitLimit.OpensAt),
			formLimitClosesAt:        optionalText(in.SubmitLimit.ClosesAt),
		}
	}
	return section
}

// optionalInt keeps an absent limit member out of the stored object.
func optionalInt(value *int) any {
	if value == nil {
		return nil
	}
	return *value
}

// optionalText keeps an absent timestamp member out of the stored object.
func optionalText(value *string) any {
	if value == nil {
		return nil
	}
	return strings.TrimSpace(*value)
}

// formConfigOf renders one stored form section for the endpoint: the field
// entries in their stored order (renumbered positions), the limits with their
// defaults filled in and the warnings of the entries that were dropped. A view
// without a form section renders the empty shape.
func formConfigOf(form map[string]any, fields []data.Field, registry *fieldtype.Registry) FormConfig {
	out := FormConfig{
		Fields:      make([]FormField, 0),
		SubmitLimit: submitLimitOf(form),
	}
	if form == nil {
		return out
	}
	if title, ok := form[formMemberTitle].(string); ok {
		out.Title = title
	}
	if description, ok := form[formMemberDescription].(string); ok {
		out.Description = description
	}
	active := make(map[string]data.Field, len(fields))
	for _, field := range fields {
		active[field.ID] = field
	}
	warned := make(map[string]struct{}, 1)
	warn := func(fieldID, code, message string) {
		if _, done := warned[fieldID]; done {
			return
		}
		warned[fieldID] = struct{}{}
		out.Warnings = append(out.Warnings, Warning{Field: fieldID, Code: code, Message: message})
	}
	entries, err := decodeFormEntries(form[formMemberFields])
	if err != nil {
		// A stored section is validated on save; a shape the decoder cannot read
		// was written before this ticket and renders as an empty form instead of
		// failing the read.
		return out
	}
	sortFormEntries(entries)
	for _, entry := range entries {
		field, ok := active[entry.fieldID]
		if !ok {
			warn(entry.fieldID, WarningFieldDeleted, "the field no longer exists and was ignored")
			continue
		}
		required := entry.required
		if required && !registry.CanBeRequired(field.Type) {
			warn(entry.fieldID, WarningConfigDegraded, "the field can no longer be required and is reported as optional")
			required = false
		}
		out.Fields = append(out.Fields, FormField{
			FieldID:  entry.fieldID,
			Required: required,
			Hint:     entry.hint,
			Hidden:   entry.hidden,
			Position: len(out.Fields),
		})
	}
	return out
}

// submitLimitOf renders the stored submission limit with its defaults filled
// in: a form without a constraint reports the empty limit instead of omitting
// the member.
func submitLimitOf(form map[string]any) FormSubmitLimit {
	out := FormSubmitLimit{}
	if form == nil {
		return out
	}
	raw, ok := form[formMemberSubmitLimit].(map[string]any)
	if !ok {
		return out
	}
	if once, ok := raw[formLimitOncePerIdentity].(bool); ok {
		out.OncePerIdentity = once
	}
	if total, ok := positiveInt(raw[formLimitTotal]); ok {
		out.Total = &total
	}
	if opens, ok := timestampOf(raw[formLimitOpensAt]); ok {
		out.OpensAt = &opens
	}
	if closes, ok := timestampOf(raw[formLimitClosesAt]); ok {
		out.ClosesAt = &closes
	}
	return out
}

// decodeFormEntries decodes the stored field list: a bare field id is the
// shorthand of an entry with the default flags, an object carries them.
func decodeFormEntries(raw any) ([]formEntry, error) {
	if raw == nil {
		return nil, nil
	}
	list, ok := raw.([]any)
	if !ok {
		return nil, errSection("config.form.fields", "form fields must be a list")
	}
	entries := make([]formEntry, 0, len(list))
	for index, item := range list {
		entry, err := decodeFormEntry(item)
		if err != nil {
			return nil, errFormShape(index, err.Error())
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

// decodeFormEntry decodes one entry of the field list.
func decodeFormEntry(raw any) (formEntry, error) {
	switch value := raw.(type) {
	case string:
		if strings.TrimSpace(value) == "" {
			return formEntry{}, errInvalidFormEntry("field_id is required")
		}
		return formEntry{fieldID: strings.TrimSpace(value)}, nil
	case map[string]any:
		entry := formEntry{}
		for member, child := range value {
			switch member {
			case "field_id":
				text, ok := child.(string)
				if !ok || strings.TrimSpace(text) == "" {
					return formEntry{}, errInvalidFormEntry("field_id must be a field id")
				}
				entry.fieldID = strings.TrimSpace(text)
			case "required":
				flag, ok := child.(bool)
				if !ok {
					return formEntry{}, errInvalidFormEntry("required must be a boolean")
				}
				entry.required = flag
			case "hidden":
				flag, ok := child.(bool)
				if !ok {
					return formEntry{}, errInvalidFormEntry("hidden must be a boolean")
				}
				entry.hidden = flag
			case "hint":
				text, ok := child.(string)
				if !ok {
					return formEntry{}, errInvalidFormEntry("hint must be a string")
				}
				entry.hint = text
			case "position":
				position, ok := nonNegativeInt(child)
				if !ok {
					return formEntry{}, errInvalidFormEntry("position must be a non-negative integer")
				}
				entry.position = position
				entry.hasPosition = true
			default:
				return formEntry{}, errInvalidFormEntry("unknown form field member: " + member)
			}
		}
		if entry.fieldID == "" {
			return formEntry{}, errInvalidFormEntry("field_id is required")
		}
		return entry, nil
	default:
		return formEntry{}, errInvalidFormEntry("a form field entry is a field id or an object")
	}
}

// sortFormEntries orders the entries by their requested position; an entry
// without one keeps its array index so a partially positioned list stays
// deterministic. The sort is stable, so equal positions keep the array order.
func sortFormEntries(entries []formEntry) {
	if len(entries) < 2 {
		return
	}
	keys := make([]int, len(entries))
	positioned := false
	for i, entry := range entries {
		if entry.hasPosition {
			positioned = true
		}
		keys[i] = entry.position
		if !entry.hasPosition {
			keys[i] = i
		}
	}
	if !positioned {
		return
	}
	sort.SliceStable(entries, func(i, j int) bool { return keys[i] < keys[j] })
}

// rewriteFormFieldOrder rewrites the form field list to the new table order: an
// entry whose field was deleted is dropped, a field the form never listed is
// appended hidden (a new table column must not appear on a form nobody edited),
// and an entry that can no longer be required loses the flag.
func rewriteFormFieldOrder(fields []data.Field, form map[string]any, registry *fieldtype.Registry) map[string]any {
	if form == nil {
		return nil
	}
	entries, err := decodeFormEntries(form[formMemberFields])
	if err != nil {
		entries = nil
	}
	current := make(map[string]formEntry, len(entries))
	for _, entry := range entries {
		current[entry.fieldID] = entry
	}
	next := make([]any, 0, len(fields))
	for _, field := range fields {
		entry, ok := current[field.ID]
		if !ok {
			next = append(next, map[string]any{"field_id": field.ID, "hidden": true})
			continue
		}
		required := entry.required && registry.CanBeRequired(field.Type)
		stored := map[string]any{"field_id": field.ID, "required": required, "hidden": entry.hidden}
		if entry.hint != "" {
			stored["hint"] = entry.hint
		}
		next = append(next, stored)
	}
	out := make(map[string]any, len(form))
	for member, value := range form {
		if member == formMemberFields {
			continue
		}
		out[member] = value
	}
	out[formMemberFields] = next
	return out
}

// formWarnings reports the degradations of a stored form section on the record
// read: an entry whose field was deleted and an entry that can no longer be
// required. It mirrors the effective read of every other configuration
// section.
func formWarnings(form map[string]any, fields []data.Field, registry *fieldtype.Registry) []Warning {
	if form == nil {
		return nil
	}
	entries, err := decodeFormEntries(form[formMemberFields])
	if err != nil {
		return nil
	}
	active := make(map[string]data.Field, len(fields))
	for _, field := range fields {
		active[field.ID] = field
	}
	out := make([]Warning, 0, 1)
	seen := make(map[string]struct{}, 1)
	warn := func(fieldID, code, message string) {
		if _, done := seen[fieldID]; done {
			return
		}
		seen[fieldID] = struct{}{}
		out = append(out, Warning{Field: fieldID, Code: code, Message: message})
	}
	for _, entry := range entries {
		field, ok := active[entry.fieldID]
		if !ok {
			warn(entry.fieldID, WarningFieldDeleted, "the field no longer exists and was ignored")
			continue
		}
		if entry.required && !registry.CanBeRequired(field.Type) {
			warn(entry.fieldID, WarningConfigDegraded, "the field can no longer be required and is reported as optional")
		}
	}
	return out
}

// validateFormSection checks a stored form section (D2.8): the members it may
// carry, the title and description bounds, one entry per field with a required
// flag the field type allows, and the submission limits. The stored field list
// may use the bare-id shorthand ticket 06 wrote; both shapes are validated and
// the array order plus the requested positions decide the form order.
func validateFormSection(byID map[string]data.Field, form map[string]any, registry *fieldtype.Registry) error {
	if form == nil {
		return nil
	}
	for _, name := range sortedFormMembers(form) {
		switch name {
		case formMemberTitle, formMemberDescription, formMemberFields, formMemberSubmitLimit:
		default:
			return errSection("config.form."+name, "unknown form member: "+name)
		}
	}
	if raw, present := form[formMemberTitle]; present {
		text, ok := raw.(string)
		if !ok {
			return errSection("config.form.title", "form title must be a string")
		}
		if len([]rune(text)) > data.MaxNameLength {
			return errSection("config.form.title", "form title must be at most 100 characters")
		}
	}
	if raw, present := form[formMemberDescription]; present {
		text, ok := raw.(string)
		if !ok {
			return errSection("config.form.description", "form description must be a string")
		}
		if len([]rune(text)) > data.MaxDescriptionLength {
			return errSection("config.form.description", "form description must be at most 1000 characters")
		}
	}
	if raw, present := form[formMemberFields]; present {
		entries, err := decodeFormEntries(raw)
		if err != nil {
			return err
		}
		seen := make(map[string]struct{}, len(entries))
		for index, entry := range entries {
			field, known := byID[entry.fieldID]
			if !known {
				return errFormEntry(index, entry.fieldID, "field is not an active field of the table")
			}
			if _, duplicate := seen[entry.fieldID]; duplicate {
				return errFormEntry(index, entry.fieldID, "the form repeats field "+entry.fieldID)
			}
			seen[entry.fieldID] = struct{}{}
			if entry.required && !registry.CanBeRequired(field.Type) {
				return errFormEntry(index, entry.fieldID,
					"a "+string(field.Type)+" field cannot be required on a form")
			}
			if len([]rune(entry.hint)) > MaxFormHintLength {
				return errFormShape(index, "a form hint must be at most 500 characters")
			}
		}
	}
	if raw, present := form[formMemberSubmitLimit]; present {
		return validateSubmitLimit(raw)
	}
	return nil
}

// validateSubmitLimit checks the submission constraint: an object of known
// members whose total is a positive integer and whose window is a valid,
// ordered RFC 3339 interval.
func validateSubmitLimit(raw any) error {
	if raw == nil {
		return nil
	}
	limit, ok := raw.(map[string]any)
	if !ok {
		return errSection("config.form.submit_limit", "submit_limit must be an object")
	}
	for _, name := range sortedFormMembers(limit) {
		switch name {
		case formLimitOncePerIdentity, formLimitTotal, formLimitOpensAt, formLimitClosesAt:
		default:
			return errSection("config.form.submit_limit."+name, "unknown submit_limit member: "+name)
		}
	}
	if value, present := limit[formLimitOncePerIdentity]; present && value != nil {
		if _, ok := value.(bool); !ok {
			return errSection("config.form.submit_limit.once_per_identity",
				"once_per_identity must be a boolean")
		}
	}
	if total, present := limit[formLimitTotal]; present && total != nil {
		if _, ok := positiveInt(total); !ok {
			return errSection("config.form.submit_limit.total", "total must be a positive integer")
		}
	}
	opens, err := formTimestamp(limit, formLimitOpensAt)
	if err != nil {
		return err
	}
	closes, err := formTimestamp(limit, formLimitClosesAt)
	if err != nil {
		return err
	}
	if opens != nil && closes != nil && !opens.Before(*closes) {
		return errSection("config.form.submit_limit.closes_at", "closes_at must be after opens_at")
	}
	return nil
}

// formTimestamp reads one timestamp member of the submission limit.
func formTimestamp(limit map[string]any, member string) (*time.Time, error) {
	raw, present := limit[member]
	if !present || raw == nil {
		return nil, nil
	}
	text, ok := raw.(string)
	if !ok {
		return nil, errSection("config.form.submit_limit."+member, member+" must be a timestamp")
	}
	parsed, err := time.Parse(time.RFC3339, strings.TrimSpace(text))
	if err != nil {
		return nil, errSection("config.form.submit_limit."+member,
			member+" must be an RFC 3339 timestamp")
	}
	utc := parsed.UTC()
	return &utc, nil
}

// normalizeFormSection orders the stored field list by the requested positions.
// The array keeps its element shapes, so the shorthand of ticket 06 stays a
// string while an object entry keeps its members.
func normalizeFormSection(form map[string]any) map[string]any {
	if form == nil {
		return nil
	}
	raw, present := form[formMemberFields]
	if !present {
		return form
	}
	list, ok := raw.([]any)
	if !ok || len(list) < 2 {
		return form
	}
	entries, err := decodeFormEntries(raw)
	if err != nil {
		return form
	}
	keys := make([]int, len(entries))
	positioned := false
	for i, entry := range entries {
		keys[i] = i
		if entry.hasPosition {
			positioned = true
			keys[i] = entry.position
		}
	}
	if !positioned {
		return form
	}
	order := make([]int, len(list))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool { return keys[order[a]] < keys[order[b]] })
	next := make([]any, len(list))
	for i, index := range order {
		next[i] = list[index]
	}
	form[formMemberFields] = next
	return form
}

// sortedFormMembers returns the member names of one section in name order, so a
// request with several unknown members always reports the same first one.
func sortedFormMembers(section map[string]any) []string {
	names := make([]string, 0, len(section))
	for name := range section {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// errInvalidFormEntry labels one entry decoding failure.
func errInvalidFormEntry(reason string) error { return formEntryError{reason: reason} }

// formEntryError carries the reason of a malformed entry without the index,
// which the caller adds.
type formEntryError struct{ reason string }

func (e formEntryError) Error() string { return e.reason }

// errFormShape is the 422 of a malformed entry at one index of the list.
func errFormShape(index int, reason string) *errs.Error {
	member := formEntryMember(index)
	return errs.Fields(reason, []map[string]any{
		errFieldDiagnostic("config.form.fields", reason),
		errFieldDiagnostic(member, reason),
	})
}

// errFormEntry is the 422 of an entry that names a field the form cannot use.
// The first diagnostic names the section, the second the exact entry, so a
// client can locate both the member and the list index.
func errFormEntry(index int, fieldID, reason string) *errs.Error {
	member := formEntryMember(index)
	e := errs.Fields(reason, []map[string]any{
		errFieldDiagnostic("config.form", reason),
		errFieldDiagnostic(member, reason),
	})
	e.Details["field"] = fieldID
	return e
}

// formEntryMember is the diagnostic name of one entry of the form field list.
func formEntryMember(index int) string {
	return "config.form.fields[" + strconv.Itoa(index) + "]"
}

// positiveInt reads a positive integer from a decoded JSON number.
func positiveInt(raw any) (int, bool) {
	value, ok := nonNegativeInt(raw)
	if !ok || value <= 0 {
		return 0, false
	}
	return value, true
}

// nonNegativeInt reads a non-negative integer from a decoded JSON number.
func nonNegativeInt(raw any) (int, bool) {
	switch value := raw.(type) {
	case int:
		return value, value >= 0
	case int32:
		return int(value), value >= 0
	case int64:
		return int(value), value >= 0
	case float64:
		if value < 0 || value != float64(int(value)) {
			return 0, false
		}
		return int(value), true
	default:
		// The API decodes numbers as json.Number, which keeps a large value from
		// rounding through float64 before it is validated.
		if number, ok := raw.(interface{ Int64() (int64, error) }); ok {
			parsed, err := number.Int64()
			if err != nil || parsed < 0 {
				return 0, false
			}
			return int(parsed), true
		}
		return 0, false
	}
}

// timestampOf reads one stored RFC 3339 timestamp.
func timestampOf(raw any) (time.Time, bool) {
	text, ok := raw.(string)
	if !ok || strings.TrimSpace(text) == "" {
		return time.Time{}, false
	}
	parsed, err := time.Parse(time.RFC3339, strings.TrimSpace(text))
	if err != nil {
		return time.Time{}, false
	}
	return parsed.UTC(), true
}

// --- handlers ---

func (s *Service) handleGetFormConfig(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	config, err := s.FormConfig(r.Context(), httpx.PathParam(r, "view_id"))
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: config}, nil
}

func (s *Service) handleUpdateFormConfig(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	var in FormConfigInput
	if err := httpx.Decode(w, r, &in); err != nil {
		return httpx.Result{}, err
	}
	config, err := s.UpdateFormConfig(r.Context(), httpx.PathParam(r, "view_id"), in)
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: config}, nil
}
