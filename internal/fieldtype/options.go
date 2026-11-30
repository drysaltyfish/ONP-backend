package fieldtype

import (
	"strconv"
	"strings"
	"unicode/utf8"
)

// Option is one select option. Options live on the field definition, not in
// the type property, because both select types share them.
type Option struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Color string `json:"color,omitempty"`
}

// MaxOptions is the built-in option cap; the effective cap comes from the
// limit.option_count configuration key and is passed to ValidateOptions.
const MaxOptions = 2000

// MaxOptionNameLength bounds one option label.
const MaxOptionNameLength = 100

// ValidateOptions checks shape, uniqueness and the option cap. max <= 0 means
// the built-in MaxOptions.
func ValidateOptions(options []Option, max int) *ValidationError {
	if max <= 0 || max > MaxOptions {
		max = MaxOptions
	}
	var errs []AttributeError
	if len(options) == 0 {
		errs = append(errs, AttributeError{Attribute: "options", Reason: "a select field needs at least one option"})
	}
	if len(options) > max {
		errs = append(errs, AttributeError{Attribute: "options", Reason: "must contain at most " + strconv.Itoa(max) + " options"})
	}
	byID := map[string]struct{}{}
	byName := map[string]struct{}{}
	for index, option := range options {
		position := "options[" + strconv.Itoa(index) + "]"
		if strings.TrimSpace(option.ID) == "" {
			errs = append(errs, AttributeError{Attribute: position + ".id", Reason: "option id is required"})
		} else if _, dup := byID[option.ID]; dup {
			errs = append(errs, AttributeError{Attribute: position + ".id", Reason: "duplicate option id " + option.ID})
		} else {
			byID[option.ID] = struct{}{}
		}
		name := strings.TrimSpace(option.Name)
		if name == "" {
			errs = append(errs, AttributeError{Attribute: position + ".name", Reason: "option name is required"})
		} else if utf8.RuneCountInString(name) > MaxOptionNameLength {
			errs = append(errs, AttributeError{Attribute: position + ".name", Reason: "option name is too long"})
		} else if _, dup := byName[strings.ToLower(name)]; dup {
			errs = append(errs, AttributeError{Attribute: position + ".name", Reason: "duplicate option name " + name})
		} else {
			byName[strings.ToLower(name)] = struct{}{}
		}
		if utf8.RuneCountInString(option.Color) > 32 {
			errs = append(errs, AttributeError{Attribute: position + ".color", Reason: "option color is too long"})
		}
	}
	if len(errs) > 0 {
		return &ValidationError{Errors: errs}
	}
	return nil
}

// FindOption returns the option with the given ID.
func FindOption(options []Option, id string) (Option, bool) {
	for _, option := range options {
		if option.ID == id {
			return option, true
		}
	}
	return Option{}, false
}

// OptionNames joins the labels of the given option IDs in order.
func OptionNames(options []Option, ids []string) []string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if option, ok := FindOption(options, id); ok {
			out = append(out, option.Name)
		}
	}
	return out
}
