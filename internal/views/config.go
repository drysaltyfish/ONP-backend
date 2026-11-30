package views

import (
	"bytes"
	"encoding/json"
	"sort"
	"strconv"
	"strings"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/query"
)

// applySections overlays the configuration sections present in raw on current.
// A present section replaces the stored one as a whole, an absent section is
// untouched; group and form are accepted only when empty because M1 does not
// store them, and an unknown section is a validation failure.
func applySections(current Config, raw map[string]json.RawMessage) (Config, error) {
	out := current
	// Sections are applied in name order so a request carrying several
	// problems always reports the same first one.
	names := make([]string, 0, len(raw))
	for name := range raw {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		payload := raw[name]
		switch name {
		case "filter":
			filter, err := decodeFilter(payload)
			if err != nil {
				return Config{}, err
			}
			out.Filter = filter
		case "sort":
			keys, err := decodeSort(payload)
			if err != nil {
				return Config{}, err
			}
			out.Sort = keys
		case "fields":
			fields, err := decodeFieldSettings(payload)
			if err != nil {
				return Config{}, err
			}
			out.Fields = fields
		case "row_height":
			height, err := decodeRowHeight(payload)
			if err != nil {
				return Config{}, err
			}
			out.RowHeight = height
		case "group":
			if !isEmptySection(payload) {
				return Config{}, errConfigUnsupported("group", "grouped views are not supported in M1")
			}
		case "form":
			if !isEmptySection(payload) {
				return Config{}, errConfigUnsupported("form", "form views are not supported in M1")
			}
		default:
			return Config{}, errValidation("unsupported view config section: "+name,
				[]map[string]any{errFieldDiagnostic("config."+name, "unsupported config section")})
		}
	}
	return out, nil
}

// isEmptySection reports a section that carries no configuration: null, an
// empty array or an empty object. M1 accepts these so a client that always
// sends the full shape is not refused, but it never stores them.
func isEmptySection(payload json.RawMessage) bool {
	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) == 0 {
		return true
	}
	switch string(trimmed) {
	case "null", "[]", "{}":
		return true
	default:
		return false
	}
}

// decodeFilter decodes the filter AST, keeping numbers as json.Number so a
// decimal value is not rounded through float64 before the compiler sees it.
func decodeFilter(payload json.RawMessage) (map[string]any, error) {
	if isEmptySection(payload) {
		return nil, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.UseNumber()
	var filter map[string]any
	if err := decoder.Decode(&filter); err != nil {
		return nil, errValidation("filter must be a filter object",
			[]map[string]any{errFieldDiagnostic("config.filter", "must be a filter object")})
	}
	if filter == nil {
		return nil, nil
	}
	return filter, nil
}

func decodeSort(payload json.RawMessage) ([]query.SortKey, error) {
	if isEmptySection(payload) {
		return nil, nil
	}
	var keys []query.SortKey
	if err := json.Unmarshal(payload, &keys); err != nil {
		return nil, errValidation("sort must be a list of sort keys",
			[]map[string]any{errFieldDiagnostic("config.sort", "must be a list of sort keys")})
	}
	return keys, nil
}

func decodeFieldSettings(payload json.RawMessage) ([]FieldSetting, error) {
	if isEmptySection(payload) {
		return nil, nil
	}
	var fields []FieldSetting
	if err := json.Unmarshal(payload, &fields); err != nil {
		return nil, errValidation("fields must be a list of field settings",
			[]map[string]any{errFieldDiagnostic("config.fields", "must be a list of field settings")})
	}
	return fields, nil
}

func decodeRowHeight(payload json.RawMessage) (string, error) {
	if isEmptySection(payload) {
		return "", nil
	}
	var height string
	if err := json.Unmarshal(payload, &height); err != nil {
		return "", errValidation("row_height must be a string",
			[]map[string]any{errFieldDiagnostic("config.row_height", "must be a string")})
	}
	return height, nil
}

// validateConfig checks a stored configuration against the active fields of
// its table and normalizes it: the field list, the filter and the sort keys may
// only reference active fields, the widths and the row height must be in
// range. The filter and sort validation is the query pipeline's own compiler,
// so a saved configuration is always readable by the read path.
func validateConfig(fields []data.Field, cfg Config) (Config, error) {
	byID := make(map[string]data.Field, len(fields))
	for _, field := range fields {
		byID[field.ID] = field
	}

	seen := make(map[string]struct{}, len(cfg.Fields))
	for _, entry := range cfg.Fields {
		if _, ok := byID[entry.Field]; !ok {
			return Config{}, errInvalidField("config.fields", entry.Field, "field is not an active field of the table")
		}
		if _, duplicate := seen[entry.Field]; duplicate {
			return Config{}, errValidation("the field list must not repeat a field",
				[]map[string]any{errFieldDiagnostic("config.fields", "duplicate field id: "+entry.Field)})
		}
		seen[entry.Field] = struct{}{}
		if entry.Width != nil && (*entry.Width < MinColumnWidth || *entry.Width > MaxColumnWidth) {
			return Config{}, errValidation("column width is out of range",
				[]map[string]any{errFieldDiagnostic("config.fields.width", "width must be between 40 and 1000")})
		}
	}

	if cfg.Filter != nil {
		for _, fieldID := range referencedFieldIDs(cfg.Filter) {
			if _, ok := byID[fieldID]; !ok {
				return Config{}, errInvalidField("config.filter", fieldID, "field is not an active field of the table")
			}
		}
		if err := query.ValidateFilter(fields, cfg.Filter); err != nil {
			return Config{}, asValidation(err, "config.filter")
		}
	}

	for _, key := range cfg.Sort {
		if _, ok := byID[key.Field]; !ok {
			return Config{}, errInvalidField("config.sort", key.Field, "field is not an active field of the table")
		}
	}
	if err := query.ValidateSort(fields, cfg.Sort); err != nil {
		return Config{}, asValidation(err, "config.sort")
	}

	switch cfg.RowHeight {
	case "", RowHeightShort:
		cfg.RowHeight = RowHeightShort
	case RowHeightMedium, RowHeightTall:
	default:
		return Config{}, errValidation("row_height must be short, medium or tall",
			[]map[string]any{errFieldDiagnostic("config.row_height", "unsupported row height: "+cfg.RowHeight)})
	}
	if cfg.Fields != nil && len(cfg.Fields) == 0 {
		cfg.Fields = nil
	}
	return cfg, nil
}

// errInvalidField is the save-time answer for a configuration that names a
// field outside the table: 422 with the offending field.
func errInvalidField(member, fieldID, reason string) *errs.Error {
	e := errs.Fields(reason, []map[string]any{errFieldDiagnostic(member, reason)})
	e.Details["field"] = fieldID
	return e
}

// referencedFieldIDs collects every field id named by a filter AST. The walk is
// structural: the compiler is the authority on the shape, this only decides
// which fields a stored configuration depends on.
func referencedFieldIDs(value any) []string {
	out := make([]string, 0, 4)
	collectFieldIDs(value, &out)
	return out
}

func collectFieldIDs(value any, out *[]string) {
	switch node := value.(type) {
	case map[string]any:
		for key, child := range node {
			if key == "field" {
				if text, ok := child.(string); ok {
					*out = append(*out, text)
					continue
				}
			}
			collectFieldIDs(child, out)
		}
	case []any:
		for _, child := range node {
			collectFieldIDs(child, out)
		}
	}
}

// defaultConfig is the configuration of the view created with a table: every
// field in table order, all visible, no width, the default sort (creation time)
// and the short row height.
func defaultConfig(fields []data.Field) Config {
	entries := make([]FieldSetting, 0, len(fields))
	for _, field := range fields {
		entries = append(entries, FieldSetting{Field: field.ID})
	}
	return Config{Fields: entries, RowHeight: RowHeightShort}
}

// rewriteFieldOrder rewrites a view field list to the new table order. The
// visibility and column width of every field that is still present are kept,
// fields the view never listed are appended as visible, and entries of deleted
// fields are dropped.
func rewriteFieldOrder(fields []data.Field, cfg Config) Config {
	current := make(map[string]FieldSetting, len(cfg.Fields))
	for _, entry := range cfg.Fields {
		current[entry.Field] = entry
	}
	next := make([]FieldSetting, 0, len(fields))
	for _, field := range fields {
		entry, ok := current[field.ID]
		if !ok {
			entry = FieldSetting{Field: field.ID}
		}
		next = append(next, entry)
	}
	cfg.Fields = next
	return cfg
}

// effectiveRead turns a stored configuration into the read request of the
// query pipeline and the degradations it reported. The mask is the visible
// field set: a field the configuration never listed stays visible (a field
// added after the view was created must not disappear from every view), a
// hidden field is left out, and a field that no longer exists is reported as a
// warning instead of failing the read. A filter that references a deleted field
// is dropped as a whole: pruning a leaf out of an or/not group would change the
// meaning of the stored filter, and the row predicate is applied on top anyway,
// so dropping it can only widen the caller's own result, never its permissions.
func effectiveRead(fields []data.Field, cfg Config) (map[string]any, []query.SortKey, []string, []Warning) {
	active := make(map[string]struct{}, len(fields))
	for _, field := range fields {
		active[field.ID] = struct{}{}
	}
	warnings := make([]Warning, 0, 1)
	warned := make(map[string]struct{}, 1)
	warn := func(fieldID string) {
		if _, done := warned[fieldID]; done {
			return
		}
		warned[fieldID] = struct{}{}
		warnings = append(warnings, Warning{
			Field:   fieldID,
			Code:    "view.field_deleted",
			Message: "the field no longer exists and was ignored",
		})
	}

	mask := make([]string, 0, len(fields))
	listed := make(map[string]struct{}, len(cfg.Fields))
	for _, entry := range cfg.Fields {
		if _, ok := active[entry.Field]; !ok {
			warn(entry.Field)
			continue
		}
		listed[entry.Field] = struct{}{}
		if !entry.Hidden {
			mask = append(mask, entry.Field)
		}
	}
	for _, field := range fields {
		if _, ok := listed[field.ID]; !ok {
			mask = append(mask, field.ID)
		}
	}

	filter := cfg.Filter
	if filter != nil {
		drop := false
		for _, fieldID := range referencedFieldIDs(filter) {
			if _, ok := active[fieldID]; !ok {
				warn(fieldID)
				drop = true
			}
		}
		if drop {
			filter = nil
		}
	}

	sort := make([]query.SortKey, 0, len(cfg.Sort))
	for _, key := range cfg.Sort {
		if _, ok := active[key.Field]; !ok {
			warn(key.Field)
			continue
		}
		sort = append(sort, key)
	}
	if len(sort) == 0 {
		sort = nil
	}
	return filter, sort, mask, warnings
}

// normalizeConfig repairs a stored configuration read from the database: a
// row height is always present and the JSON arrays are never null.
func normalizeConfig(cfg Config) Config {
	switch cfg.RowHeight {
	case RowHeightShort, RowHeightMedium, RowHeightTall:
	default:
		cfg.RowHeight = DefaultRowHeight
	}
	return cfg
}

// normalizeViewName trims and validates a view name.
func normalizeViewName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", errValidation("name is required",
			[]map[string]any{errFieldDiagnostic("name", "name is required")})
	}
	if len([]rune(name)) > data.MaxNameLength {
		return "", errValidation("name is too long",
			[]map[string]any{errFieldDiagnostic("name", "name must be at most 100 characters")})
	}
	return name, nil
}

// copyName builds the name of a duplicated view: the source name with the copy
// suffix, truncated to the name limit, and a counter until it is unique.
func copyName(source string, taken func(string) bool) string {
	base := strings.TrimSpace(source)
	suffix := CopySuffix
	maxBase := data.MaxNameLength - len([]rune(suffix))
	runes := []rune(base)
	if len(runes) > maxBase {
		runes = runes[:maxBase]
	}
	base = string(runes)
	candidate := base + suffix
	for i := 2; taken(candidate); i++ {
		ending := " " + strconv.Itoa(i)
		trimmed := []rune(base)
		if limit := maxBase - len([]rune(ending)); len(trimmed) > limit {
			trimmed = trimmed[:limit]
		}
		candidate = string(trimmed) + suffix + ending
	}
	return candidate
}
