package fieldtype

// ValidationError collects every rejected attribute of one property object.
type ValidationError struct {
	Errors []AttributeError
}

// AttributeError is one invalid property attribute. The attribute name is
// dotted (property.precision) so the API layer can report it verbatim in
// details.fields[].field.
type AttributeError struct {
	Attribute string
	Reason    string
}

func (e AttributeError) Error() string { return e.Attribute + " " + e.Reason }

func (e *ValidationError) Error() string {
	if len(e.Errors) == 0 {
		return "invalid property"
	}
	return e.Errors[0].Attribute + " " + e.Errors[0].Reason
}

func attributeError(attribute, reason string) *ValidationError {
	return &ValidationError{Errors: []AttributeError{{Attribute: attribute, Reason: reason}}}
}

// ValueError reports a cell value that cannot be normalized to its type.
type ValueError struct {
	Type   Type
	Reason string
}

func (e *ValueError) Error() string { return string(e.Type) + " " + e.Reason }

func valueError(t Type, reason string) *ValueError { return &ValueError{Type: t, Reason: reason} }
