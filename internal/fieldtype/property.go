package fieldtype

import (
	"encoding/json"
	"sort"
	"strconv"
	"time"
)

// m1Registrations is the complete declaration of the fourteen M1 types. The
// registration order is the presentation order of the type picker.
func m1Registrations() []Registration {
	return []Registration{
		{
			Type: Text, Label: m1Labels[Text], Kind: KindText, Index: IndexSpec{},
			Operators:      OperatorsByType[Text],
			PrimaryAllowed: true, UniqueAllowed: true, RequiredAllowed: true,
			Conversions:       []Type{SingleSelect, MultiSelect},
			Default:           map[string]any{"max_length": int64(100000)},
			NormalizeProperty: textProperty,
			NormalizeValue:    normalizeText,
			ConvertValue:      textConvert,
		},
		{
			Type: Number, Label: m1Labels[Number], Kind: KindDecimal, Index: IndexSpec{Kind: IndexBTreeNumber},
			Comparable:     true,
			Operators:      OperatorsByType[Number],
			PrimaryAllowed: true, UniqueAllowed: true, RequiredAllowed: true,
			Conversions:       []Type{Text},
			Default:           map[string]any{"precision": int64(0), "max_digits": int64(MaxNumberDigits)},
			NormalizeProperty: numberProperty,
			NormalizeValue:    normalizeNumber,
			ConvertValue:      numberConvert,
		},
		{
			Type: SingleSelect, Label: m1Labels[SingleSelect], Kind: KindOptionID, Index: IndexSpec{Kind: IndexBTreeText, Grouped: true},
			Operators:      OperatorsByType[SingleSelect],
			PrimaryAllowed: false, UniqueAllowed: true, RequiredAllowed: true,
			Conversions:       []Type{Text},
			Default:           map[string]any{},
			NormalizeProperty: noProperty,
			NormalizeValue:    normalizeSingleSelect,
			ConvertValue:      selectConvert,
		},
		{
			Type: MultiSelect, Label: m1Labels[MultiSelect], Kind: KindOptionIDs, Index: IndexSpec{Kind: IndexGIN},
			Operators:      OperatorsByType[MultiSelect],
			PrimaryAllowed: false, UniqueAllowed: false, RequiredAllowed: true,
			Conversions:       []Type{Text},
			Default:           map[string]any{},
			NormalizeProperty: noProperty,
			NormalizeValue:    normalizeMultiSelect,
			ConvertValue:      selectConvert,
		},
		{
			Type: Date, Label: m1Labels[Date], Kind: KindDate, Index: IndexSpec{Kind: IndexBTreeDate, Grouped: true},
			Comparable:     true,
			Operators:      OperatorsByType[Date],
			PrimaryAllowed: true, UniqueAllowed: true, RequiredAllowed: true,
			Conversions:       []Type{Text},
			Default:           map[string]any{"format": "date"},
			NormalizeProperty: dateProperty,
			NormalizeValue:    normalizeDate,
			ConvertValue:      dateConvert,
		},
		{
			Type: Checkbox, Label: m1Labels[Checkbox], Kind: KindBool, Index: IndexSpec{Kind: IndexBTreeText, Grouped: true},
			Operators:      OperatorsByType[Checkbox],
			PrimaryAllowed: false, UniqueAllowed: false, RequiredAllowed: true,
			Conversions:       []Type{Text},
			Default:           map[string]any{"default": false},
			NormalizeProperty: checkboxProperty,
			NormalizeValue:    normalizeCheckbox,
			ConvertValue:      checkboxConvert,
		},
		{
			Type: User, Label: m1Labels[User], Kind: KindUserIDs, Index: IndexSpec{Kind: IndexGIN, Grouped: true},
			Operators:      OperatorsByType[User],
			PrimaryAllowed: false, UniqueAllowed: false, RequiredAllowed: true,
			Default:           map[string]any{"multiple": false},
			NormalizeProperty: userProperty,
			NormalizeValue:    normalizeUser,
		},
		{
			Type: Phone, Label: m1Labels[Phone], Kind: KindText, Index: IndexSpec{},
			Operators:      OperatorsByType[Phone],
			PrimaryAllowed: true, UniqueAllowed: true, RequiredAllowed: true,
			Default:           map[string]any{},
			NormalizeProperty: noProperty,
			NormalizeValue:    normalizePhone,
		},
		{
			Type: URL, Label: m1Labels[URL], Kind: KindText, Index: IndexSpec{},
			Operators:      OperatorsByType[URL],
			PrimaryAllowed: true, UniqueAllowed: true, RequiredAllowed: true,
			Default:           map[string]any{},
			NormalizeProperty: noProperty,
			NormalizeValue:    normalizeURL,
		},
		{
			Type: AutoNumber, Label: m1Labels[AutoNumber], Kind: KindInteger, Index: IndexSpec{Kind: IndexBTreeText},
			Comparable: true, ServerAssigned: true,
			Operators:      OperatorsByType[AutoNumber],
			PrimaryAllowed: false, UniqueAllowed: false, RequiredAllowed: false,
			Default:           map[string]any{},
			NormalizeProperty: noProperty,
			NormalizeValue:    normalizeAutoNumber,
		},
		{
			Type: CreatedTime, Label: m1Labels[CreatedTime], Kind: KindTimestamp, Index: IndexSpec{},
			Comparable: true, System: true, ServerAssigned: true,
			Operators:      OperatorsByType[CreatedTime],
			PrimaryAllowed: false, UniqueAllowed: false, RequiredAllowed: false,
			Default:           map[string]any{},
			NormalizeProperty: noProperty,
			NormalizeValue:    normalizeTimestamp,
		},
		{
			Type: CreatedBy, Label: m1Labels[CreatedBy], Kind: KindUserID, Index: IndexSpec{},
			System: true, ServerAssigned: true,
			Operators:      OperatorsByType[CreatedBy],
			PrimaryAllowed: false, UniqueAllowed: false, RequiredAllowed: false,
			Default:           map[string]any{},
			NormalizeProperty: noProperty,
			NormalizeValue:    normalizeUserID,
		},
		{
			Type: UpdatedTime, Label: m1Labels[UpdatedTime], Kind: KindTimestamp, Index: IndexSpec{},
			Comparable: true, System: true, ServerAssigned: true,
			Operators:      OperatorsByType[UpdatedTime],
			PrimaryAllowed: false, UniqueAllowed: false, RequiredAllowed: false,
			Default:           map[string]any{},
			NormalizeProperty: noProperty,
			NormalizeValue:    normalizeTimestamp,
		},
		{
			Type: UpdatedBy, Label: m1Labels[UpdatedBy], Kind: KindUserID, Index: IndexSpec{},
			System: true, ServerAssigned: true,
			Operators:      OperatorsByType[UpdatedBy],
			PrimaryAllowed: false, UniqueAllowed: false, RequiredAllowed: false,
			Default:           map[string]any{},
			NormalizeProperty: noProperty,
			NormalizeValue:    normalizeUserID,
		},
	}
}

// unknownKeys rejects every property attribute the type does not declare. It
// is the reason a number field carrying a date format fails with 422.
func unknownKeys(input map[string]any, allowed ...string) *ValidationError {
	set := make(map[string]struct{}, len(allowed))
	for _, key := range allowed {
		set[key] = struct{}{}
	}
	var errs []AttributeError
	for key := range input {
		if _, ok := set[key]; ok {
			continue
		}
		errs = append(errs, AttributeError{Attribute: "property." + key, Reason: "unknown attribute for this field type"})
	}
	if len(errs) == 0 {
		return nil
	}
	sort.Slice(errs, func(i, j int) bool { return errs[i].Attribute < errs[j].Attribute })
	return &ValidationError{Errors: errs}
}

func textProperty(input map[string]any) (map[string]any, error) {
	out := map[string]any{"max_length": int64(100000)}
	if invalid := unknownKeys(input, "max_length"); invalid != nil {
		return nil, invalid
	}
	if raw, ok := input["max_length"]; ok {
		value, ok := NumberOf(raw)
		if !ok || value < 1 || value > 100000 {
			return nil, attributeError("property.max_length", "must be an integer between 1 and 100000")
		}
		out["max_length"] = value
	}
	return out, nil
}

func numberProperty(input map[string]any) (map[string]any, error) {
	out := map[string]any{"precision": int64(0), "max_digits": int64(MaxNumberDigits)}
	if invalid := unknownKeys(input, "precision", "max_digits", "min", "max"); invalid != nil {
		return nil, invalid
	}
	if raw, ok := input["precision"]; ok {
		value, ok := NumberOf(raw)
		if !ok || value < 0 || value > 6 {
			return nil, attributeError("property.precision", "must be an integer between 0 and 6")
		}
		out["precision"] = value
	}
	if raw, ok := input["max_digits"]; ok {
		value, ok := NumberOf(raw)
		if !ok || value < 1 || value > MaxNumberDigits {
			return nil, attributeError("property.max_digits", "must be an integer between 1 and "+strconv.FormatInt(MaxNumberDigits, 10))
		}
		out["max_digits"] = value
	}
	var errs []AttributeError
	if raw, ok := input["min"]; ok {
		value, err := decimalAttribute(raw)
		if err != nil {
			errs = append(errs, AttributeError{Attribute: "property.min", Reason: "must be a decimal number"})
		} else {
			out["min"] = value
		}
	}
	if raw, ok := input["max"]; ok {
		value, err := decimalAttribute(raw)
		if err != nil {
			errs = append(errs, AttributeError{Attribute: "property.max", Reason: "must be a decimal number"})
		} else {
			out["max"] = value
		}
	}
	if len(errs) > 0 {
		return nil, &ValidationError{Errors: errs}
	}
	minimum, hasMin := out["min"].(string)
	maximum, hasMax := out["max"].(string)
	if hasMin && hasMax && compareDecimals(minimum, maximum) > 0 {
		return nil, attributeError("property.min", "min must not be greater than max")
	}
	return out, nil
}

func dateProperty(input map[string]any) (map[string]any, error) {
	out := map[string]any{"format": "date"}
	if invalid := unknownKeys(input, "format", "timezone"); invalid != nil {
		return nil, invalid
	}
	format := "date"
	if raw, ok := input["format"]; ok {
		value, ok := raw.(string)
		if !ok || (value != "date" && value != "datetime") {
			return nil, attributeError("property.format", "must be date or datetime")
		}
		format = value
	}
	out["format"] = format
	if raw, ok := input["timezone"]; ok {
		value, ok := raw.(string)
		if !ok || value == "" {
			return nil, attributeError("property.timezone", "must be a time zone name")
		}
		if format != "datetime" {
			return nil, attributeError("property.timezone", "timezone requires format datetime")
		}
		if _, err := time.LoadLocation(value); err != nil {
			return nil, attributeError("property.timezone", "unknown time zone: "+value)
		}
		out["timezone"] = value
	}
	return out, nil
}

func checkboxProperty(input map[string]any) (map[string]any, error) {
	out := map[string]any{"default": false}
	if invalid := unknownKeys(input, "default"); invalid != nil {
		return nil, invalid
	}
	if raw, ok := input["default"]; ok {
		value, ok := raw.(bool)
		if !ok {
			return nil, attributeError("property.default", "must be a boolean")
		}
		out["default"] = value
	}
	return out, nil
}

func userProperty(input map[string]any) (map[string]any, error) {
	out := map[string]any{"multiple": false}
	if invalid := unknownKeys(input, "multiple"); invalid != nil {
		return nil, invalid
	}
	if raw, ok := input["multiple"]; ok {
		value, ok := raw.(bool)
		if !ok {
			return nil, attributeError("property.multiple", "must be a boolean")
		}
		out["multiple"] = value
	}
	return out, nil
}

func noProperty(input map[string]any) (map[string]any, error) {
	if invalid := unknownKeys(input); invalid != nil {
		return nil, invalid
	}
	return map[string]any{}, nil
}

// decimalAttribute accepts a decimal string or a JSON number and returns its
// canonical string form, so min/max keep precision across transport.
func decimalAttribute(raw any) (string, error) {
	switch value := raw.(type) {
	case string:
		canonical, ok := canonicalDecimal(value)
		if !ok {
			return "", ErrUnknownType
		}
		return canonical, nil
	case json.Number:
		return decimalAttribute(value.String())
	case float64:
		return decimalAttribute(strconv.FormatFloat(value, 'f', -1, 64))
	case int:
		return decimalAttribute(strconv.Itoa(value))
	case int64:
		return decimalAttribute(strconv.FormatInt(value, 10))
	default:
		return "", ErrUnknownType
	}
}

// NumberOf reads an integer out of a decoded JSON number or a typed Go
// integer. Request bodies decode with json.Number, so every consumer of a
// numeric map member goes through this helper instead of a bespoke assertion.
func NumberOf(raw any) (int64, bool) {
	switch value := raw.(type) {
	case int:
		return int64(value), true
	case int32:
		return int64(value), true
	case int64:
		return value, true
	case float64:
		if float64(int64(value)) != value {
			return 0, false
		}
		return int64(value), true
	case json.Number:
		parsed, err := strconv.ParseInt(value.String(), 10, 64)
		if err != nil {
			return 0, false
		}
		return parsed, true
	default:
		return 0, false
	}
}
