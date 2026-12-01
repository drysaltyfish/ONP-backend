package fieldtype

import (
	"encoding/json"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	// MaxMembers bounds a multi-value user cell.
	MaxMembers = 1000
	// MaxNumberDigits bounds the decimal digits of one number cell. The number
	// field is indexed by casting data->>key to numeric and a filter compares
	// canonical decimals; a value of forty thousand digits would make both
	// unbounded, and the cast rejects it in the database as a 500 instead of a
	// 422. 38 is the widest exact decimal the data layer declares, so anything
	// the API accepts is storable and indexable by construction.
	MaxNumberDigits = 38
	// MaxPhoneLength bounds a phone value.
	MaxPhoneLength = 32
	// MaxURLLength bounds a hyperlink value.
	MaxURLLength = 2048
	// DateLayout is the canonical storage form of a date-only value.
	DateLayout = "2006-01-02"
	// TimestampLayout is the canonical storage form of a date-time value: UTC
	// with second precision.
	TimestampLayout = "2006-01-02T15:04:05Z"
)

func normalizeText(raw any, ctx ValueContext) (any, error) {
	value, ok := raw.(string)
	if !ok {
		return nil, valueError(Text, "must be a string")
	}
	limit := int64(100000)
	if configured, ok := NumberOf(ctx.Property["max_length"]); ok && configured > 0 {
		limit = configured
	}
	if int64(utf8.RuneCountInString(value)) > limit {
		return nil, valueError(Text, "must be at most "+strconv.FormatInt(limit, 10)+" characters")
	}
	return value, nil
}

func normalizeNumber(raw any, ctx ValueContext) (any, error) {
	text, ok := numericText(raw)
	if !ok {
		return nil, valueError(Number, "must be a decimal number")
	}
	canonical, ok := canonicalDecimal(text)
	if !ok {
		return nil, valueError(Number, "must be a decimal number")
	}
	precision := int64(0)
	if configured, ok := NumberOf(ctx.Property["precision"]); ok {
		precision = configured
	}
	if int64(decimalPlaces(canonical)) > precision {
		return nil, valueError(Number, "must have at most "+strconv.FormatInt(precision, 10)+" decimal places")
	}
	// The digit cap is enforced here, in the type's own normalizer, so an
	// over-long value is rejected as a 422 before it can reach the numeric cast
	// of the index. A field may tighten the default; it may not raise it.
	digits := int64(decimalDigits(canonical))
	limit := int64(MaxNumberDigits)
	if configured, ok := NumberOf(ctx.Property["max_digits"]); ok && configured > 0 && configured < limit {
		limit = configured
	}
	if digits > limit {
		return nil, valueError(Number, "must have at most "+strconv.FormatInt(limit, 10)+" digits")
	}
	if minimum, ok := ctx.Property["min"].(string); ok && compareDecimals(canonical, minimum) < 0 {
		return nil, valueError(Number, "must be greater than or equal to "+minimum)
	}
	if maximum, ok := ctx.Property["max"].(string); ok && compareDecimals(canonical, maximum) > 0 {
		return nil, valueError(Number, "must be less than or equal to "+maximum)
	}
	return canonical, nil
}

func normalizeSingleSelect(raw any, ctx ValueContext) (any, error) {
	value, ok := raw.(string)
	if !ok {
		return nil, valueError(SingleSelect, "must be an option id")
	}
	if _, found := FindOption(ctx.Options, value); !found {
		return nil, valueError(SingleSelect, "option does not exist: "+value)
	}
	return value, nil
}

func normalizeMultiSelect(raw any, ctx ValueContext) (any, error) {
	values, ok := stringList(raw)
	if !ok {
		return nil, valueError(MultiSelect, "must be an array of option ids")
	}
	out := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		if _, found := FindOption(ctx.Options, value); !found {
			return nil, valueError(MultiSelect, "option does not exist: "+value)
		}
		if _, duplicate := seen[value]; duplicate {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	return out, nil
}

func normalizeDate(raw any, ctx ValueContext) (any, error) {
	value, ok := raw.(string)
	if !ok {
		return nil, valueError(Date, "must be a date string")
	}
	format := "date"
	if configured, ok := ctx.Property["format"].(string); ok && configured != "" {
		format = configured
	}
	if format == "datetime" {
		location := time.UTC
		if name, ok := ctx.Property["timezone"].(string); ok && name != "" {
			if loaded, err := time.LoadLocation(name); err == nil {
				location = loaded
			}
		}
		if parsed, err := time.Parse(time.RFC3339, value); err == nil {
			return parsed.UTC().Format(TimestampLayout), nil
		}
		if parsed, err := time.ParseInLocation("2006-01-02T15:04:05", value, location); err == nil {
			return parsed.UTC().Format(TimestampLayout), nil
		}
		return nil, valueError(Date, "must be an RFC3339 date-time")
	}
	if parsed, err := time.Parse(DateLayout, value); err == nil {
		return parsed.Format(DateLayout), nil
	}
	if parsed, err := time.Parse(time.RFC3339, value); err == nil {
		return parsed.UTC().Format(DateLayout), nil
	}
	return nil, valueError(Date, "must be a date in YYYY-MM-DD form")
}

func normalizeCheckbox(raw any, _ ValueContext) (any, error) {
	value, ok := raw.(bool)
	if !ok {
		return nil, valueError(Checkbox, "must be a boolean")
	}
	return value, nil
}

func normalizeUser(raw any, ctx ValueContext) (any, error) {
	multiple, _ := ctx.Property["multiple"].(bool)
	if !multiple {
		value, ok := raw.(string)
		if !ok || strings.TrimSpace(value) == "" {
			return nil, valueError(User, "must be a user id")
		}
		return strings.TrimSpace(value), nil
	}
	values, ok := stringList(raw)
	if !ok {
		return nil, valueError(User, "must be an array of user ids")
	}
	if len(values) > MaxMembers {
		return nil, valueError(User, "must contain at most "+strconv.Itoa(MaxMembers)+" users")
	}
	out := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			return nil, valueError(User, "user ids must not be empty")
		}
		if _, duplicate := seen[value]; duplicate {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	return out, nil
}

func normalizePhone(raw any, _ ValueContext) (any, error) {
	value, ok := raw.(string)
	if !ok {
		return nil, valueError(Phone, "must be a string")
	}
	trimmed := strings.TrimSpace(value)
	if len(trimmed) > MaxPhoneLength {
		return nil, valueError(Phone, "must be at most "+strconv.Itoa(MaxPhoneLength)+" characters")
	}
	digits := 0
	for index, r := range trimmed {
		if r >= '0' && r <= '9' {
			digits++
			continue
		}
		switch r {
		case ' ', '-', '(', ')':
			continue
		case '+':
			if index != 0 {
				return nil, valueError(Phone, "the plus sign is only allowed at the start")
			}
		default:
			return nil, valueError(Phone, "contains an unsupported character")
		}
	}
	if digits < 3 {
		return nil, valueError(Phone, "must contain at least three digits")
	}
	return trimmed, nil
}

func normalizeURL(raw any, _ ValueContext) (any, error) {
	value, ok := raw.(string)
	if !ok {
		return nil, valueError(URL, "must be a string")
	}
	trimmed := strings.TrimSpace(value)
	if len(trimmed) > MaxURLLength {
		return nil, valueError(URL, "must be at most "+strconv.Itoa(MaxURLLength)+" characters")
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return nil, valueError(URL, "is not a valid URL")
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return nil, valueError(URL, "must use the http or https scheme")
	}
	if parsed.Host == "" {
		return nil, valueError(URL, "must include a host")
	}
	return trimmed, nil
}

func normalizeAutoNumber(raw any, _ ValueContext) (any, error) {
	value, ok := NumberOf(raw)
	if !ok {
		return nil, valueError(AutoNumber, "must be an integer")
	}
	return value, nil
}

func normalizeTimestamp(raw any, _ ValueContext) (any, error) {
	value, ok := raw.(string)
	if !ok {
		return nil, valueError(CreatedTime, "must be an RFC3339 timestamp")
	}
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return nil, valueError(CreatedTime, "must be an RFC3339 timestamp")
	}
	return parsed.UTC().Format(TimestampLayout), nil
}

func normalizeUserID(raw any, _ ValueContext) (any, error) {
	value, ok := raw.(string)
	if !ok || strings.TrimSpace(value) == "" {
		return nil, valueError(CreatedBy, "must be a user id")
	}
	return strings.TrimSpace(value), nil
}

// numericText extracts the decimal text of a JSON string or number.
func numericText(raw any) (string, bool) {
	switch value := raw.(type) {
	case string:
		return value, true
	case int:
		return strconv.Itoa(value), true
	case int64:
		return strconv.FormatInt(value, 10), true
	case float64:
		return strconv.FormatFloat(value, 'f', -1, 64), true
	case json.Number:
		return value.String(), true
	default:
		return "", false
	}
}

// stringList accepts both decoded JSON arrays and typed slices.
func stringList(raw any) ([]string, bool) {
	switch value := raw.(type) {
	case []string:
		out := make([]string, len(value))
		copy(out, value)
		return out, true
	case []any:
		out := make([]string, 0, len(value))
		for _, item := range value {
			text, ok := item.(string)
			if !ok {
				return nil, false
			}
			out = append(out, text)
		}
		return out, true
	default:
		return nil, false
	}
}
