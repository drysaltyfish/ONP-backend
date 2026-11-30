package fieldtype

import "strings"

// textConvert converts text to a select value. Each distinct text becomes an
// option: the caller's OptionFor creates it and returns its ID.
func textConvert(raw any, target Type, ctx ConvertContext) (any, error) {
	value, ok := raw.(string)
	if !ok {
		return nil, valueError(Text, "value is not text")
	}
	if strings.TrimSpace(value) == "" {
		return nil, nil
	}
	switch target {
	case SingleSelect:
		if ctx.OptionFor == nil {
			return nil, ErrConversionNotAllowed
		}
		return ctx.OptionFor(strings.TrimSpace(value))
	case MultiSelect:
		if ctx.OptionFor == nil {
			return nil, ErrConversionNotAllowed
		}
		id, err := ctx.OptionFor(strings.TrimSpace(value))
		if err != nil {
			return nil, err
		}
		return []string{id}, nil
	default:
		return nil, ErrConversionNotAllowed
	}
}

// selectConvert converts a select value back to text: the option labels
// joined with a comma. Unknown options are kept by ID so no data is lost.
func selectConvert(raw any, target Type, ctx ConvertContext) (any, error) {
	if target != Text {
		return nil, ErrConversionNotAllowed
	}
	label := func(id string) string {
		if option, found := FindOption(ctx.SourceOptions, id); found {
			return option.Name
		}
		return id
	}
	switch value := raw.(type) {
	case string:
		return label(value), nil
	case []string:
		names := make([]string, 0, len(value))
		for _, id := range value {
			names = append(names, label(id))
		}
		return strings.Join(names, ", "), nil
	case []any:
		names := make([]string, 0, len(value))
		for _, item := range value {
			id, ok := item.(string)
			if !ok {
				return nil, valueError(MultiSelect, "value is not an option id")
			}
			names = append(names, label(id))
		}
		return strings.Join(names, ", "), nil
	default:
		return nil, ErrConversionNotAllowed
	}
}

// numberConvert renders a decimal as text.
func numberConvert(raw any, target Type, ctx ConvertContext) (any, error) {
	if target != Text {
		return nil, ErrConversionNotAllowed
	}
	text, ok := numericText(raw)
	if !ok {
		return nil, valueError(Number, "value is not a number")
	}
	canonical, ok := canonicalDecimal(text)
	if !ok {
		return nil, valueError(Number, "value is not a number")
	}
	return canonical, nil
}

// dateConvert renders the canonical date form as text.
func dateConvert(raw any, target Type, ctx ConvertContext) (any, error) {
	if target != Text {
		return nil, ErrConversionNotAllowed
	}
	value, ok := raw.(string)
	if !ok {
		return nil, valueError(Date, "value is not a date")
	}
	return value, nil
}

// checkboxConvert renders a boolean as the text true or false.
func checkboxConvert(raw any, target Type, ctx ConvertContext) (any, error) {
	if target != Text {
		return nil, ErrConversionNotAllowed
	}
	value, ok := raw.(bool)
	if !ok {
		return nil, valueError(Checkbox, "value is not a boolean")
	}
	if value {
		return "true", nil
	}
	return "false", nil
}
