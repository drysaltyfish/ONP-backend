// Package fieldtype is the field type registry of the data model. It owns the
// declaration of every field type: its property schema and defaults, value
// normalization, comparability and operators, index strategy, and the
// primary/unique rules. Ticket 07 normalizes record values with it, ticket 08
// reads operators and comparability from it, and ticket 11 registers the link
// type through Register.
package fieldtype

import (
	"errors"
	"sync"
)

var (
	// ErrUnknownType reports a type identifier the registry does not know.
	ErrUnknownType = errors.New("unknown field type")
	// ErrConversionNotAllowed reports a type change outside the whitelist.
	ErrConversionNotAllowed = errors.New("field type conversion is not allowed")
)

// ValueContext carries everything a value normalizer needs: the field
// property and the resolved select options.
type ValueContext struct {
	Property map[string]any
	Options  []Option
}

// ConvertContext carries the source and target declarations plus the option
// resolver a converter may call. OptionFor returns the option ID of a label in
// the target select field and creates the option when the caller allows it.
type ConvertContext struct {
	SourceProperty map[string]any
	TargetProperty map[string]any
	SourceOptions  []Option
	TargetOptions  []Option
	OptionFor      func(label string) (string, error)
}

// Registration declares one field type. The three function fields are the
// extension points; a new type registers a complete declaration instead of
// changing a switch somewhere else.
type Registration struct {
	Type  Type
	Label string
	Kind  ValueKind
	// Index is the expression-index strategy of the type; IndexNone means the
	// data layer creates no index for it.
	Index IndexKind
	// Comparable reports whether ordering operators and sorting are allowed.
	Comparable bool
	// Operators are the filter operators ticket 08 may accept for the type.
	Operators []string
	// PrimaryAllowed reports whether the type may be the primary (index) field.
	PrimaryAllowed bool
	// UniqueAllowed reports whether the unique constraint may be enabled.
	UniqueAllowed bool
	// RequiredAllowed reports whether the required flag may be enabled. Only
	// client-writable value types allow it.
	RequiredAllowed bool
	// System marks the fields created together with a table (created/updated
	// time and by). They are not client-creatable, not counted in field_count
	// and structurally immutable.
	System bool
	// ServerAssigned marks types whose values the server writes: the system
	// fields and the auto-number field. Ticket 07 rejects client writes to
	// them.
	ServerAssigned bool
	// Conversions are the target types this type may convert to.
	Conversions []Type
	// Default is the normalized default property of a fresh field.
	Default map[string]any
	// NormalizeProperty validates and canonicalizes a property object.
	NormalizeProperty func(input map[string]any) (map[string]any, error)
	// NormalizeValue validates and canonicalizes one cell value.
	NormalizeValue func(raw any, ctx ValueContext) (any, error)
	// ConvertValue converts one value to target; nil when the type converts to
	// nothing.
	ConvertValue func(raw any, target Type, ctx ConvertContext) (any, error)
}

// Registry is the extensible field type registry. It is safe for concurrent
// use; registrations normally happen during composition.
type Registry struct {
	mu     sync.RWMutex
	byType map[Type]Registration
	order  []Type
}

// NewRegistry returns an empty registry.
func NewRegistry() *Registry {
	return &Registry{byType: map[Type]Registration{}}
}

// M1 returns a registry with the fourteen M1 field types registered.
func M1() *Registry {
	r := NewRegistry()
	for _, registration := range m1Registrations() {
		if err := r.Register(registration); err != nil {
			panic(err)
		}
	}
	return r
}

var defaultRegistry = M1()

// Default returns the process-wide registry. Slices that add types register
// them here once during composition (ticket 11 registers link).
func Default() *Registry { return defaultRegistry }

// Register adds one type. Re-registering the same type is an error so that a
// duplicated registration is a programming error rather than a silent
// override.
func (r *Registry) Register(registration Registration) error {
	if registration.Type == "" {
		return errors.New("field type is required")
	}
	if registration.NormalizeProperty == nil {
		return errors.New("field type " + string(registration.Type) + " has no property normalizer")
	}
	if registration.NormalizeValue == nil {
		return errors.New("field type " + string(registration.Type) + " has no value normalizer")
	}
	if registration.Default == nil {
		registration.Default = map[string]any{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.byType[registration.Type]; exists {
		return errors.New("field type already registered: " + string(registration.Type))
	}
	r.byType[registration.Type] = registration
	r.order = append(r.order, registration.Type)
	return nil
}

// Lookup returns one declaration.
func (r *Registry) Lookup(t Type) (Registration, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	registration, ok := r.byType[t]
	return registration, ok
}

// Exists reports whether a type is registered.
func (r *Registry) Exists(t Type) bool {
	_, ok := r.Lookup(t)
	return ok
}

// Types lists the registered types in registration order.
func (r *Registry) Types() []Type {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Type, len(r.order))
	copy(out, r.order)
	return out
}

// ValidateProperty validates and canonicalizes a property object. An absent
// property becomes the type defaults.
func (r *Registry) ValidateProperty(t Type, input map[string]any) (map[string]any, error) {
	registration, ok := r.Lookup(t)
	if !ok {
		return nil, ErrUnknownType
	}
	if input == nil {
		input = map[string]any{}
	}
	return registration.NormalizeProperty(input)
}

// DefaultProperty returns the default property of a type.
func (r *Registry) DefaultProperty(t Type) map[string]any {
	registration, ok := r.Lookup(t)
	if !ok {
		return map[string]any{}
	}
	out := make(map[string]any, len(registration.Default))
	for key, value := range registration.Default {
		out[key] = value
	}
	return out
}

// NormalizeValue validates and canonicalizes one cell value for a type.
func (r *Registry) NormalizeValue(t Type, ctx ValueContext, raw any) (any, error) {
	registration, ok := r.Lookup(t)
	if !ok {
		return nil, ErrUnknownType
	}
	if raw == nil {
		return nil, nil
	}
	return registration.NormalizeValue(raw, ctx)
}

// Label returns the display name of a type.
func (r *Registry) Label(t Type) string {
	if registration, ok := r.Lookup(t); ok {
		return registration.Label
	}
	return string(t)
}

// Kind returns the normalized value shape of a type.
func (r *Registry) Kind(t Type) ValueKind {
	if registration, ok := r.Lookup(t); ok {
		return registration.Kind
	}
	return ""
}

// IndexKind returns the expression-index strategy of a type.
func (r *Registry) IndexKind(t Type) IndexKind {
	if registration, ok := r.Lookup(t); ok {
		return registration.Index
	}
	return IndexNone
}

// Comparable reports whether ordering is allowed for a type.
func (r *Registry) Comparable(t Type) bool {
	registration, ok := r.Lookup(t)
	return ok && registration.Comparable
}

// Operators returns the operators ticket 08 may accept for a type.
func (r *Registry) Operators(t Type) []string {
	registration, ok := r.Lookup(t)
	if !ok {
		return nil
	}
	out := make([]string, len(registration.Operators))
	copy(out, registration.Operators)
	return out
}

// SupportsOperator reports whether the operator is allowed for the type.
func (r *Registry) SupportsOperator(t Type, op string) bool {
	registration, ok := r.Lookup(t)
	if !ok {
		return false
	}
	for _, candidate := range registration.Operators {
		if candidate == op {
			return true
		}
	}
	return false
}

// CanBePrimary reports whether the type may be the primary field.
func (r *Registry) CanBePrimary(t Type) bool {
	registration, ok := r.Lookup(t)
	return ok && registration.PrimaryAllowed
}

// CanBeUnique reports whether the type may enable the unique constraint.
func (r *Registry) CanBeUnique(t Type) bool {
	registration, ok := r.Lookup(t)
	return ok && registration.UniqueAllowed
}

// CanBeRequired reports whether the type may enable the required flag.
func (r *Registry) CanBeRequired(t Type) bool {
	registration, ok := r.Lookup(t)
	return ok && registration.RequiredAllowed
}

// IsSystem reports whether the type is created together with a table and is
// structurally immutable.
func (r *Registry) IsSystem(t Type) bool {
	registration, ok := r.Lookup(t)
	return ok && registration.System
}

// IsServerAssigned reports whether the server writes the values of the type.
// Ticket 07 rejects client writes to these fields with 422 field.readonly.
func (r *Registry) IsServerAssigned(t Type) bool {
	registration, ok := r.Lookup(t)
	return ok && registration.ServerAssigned
}

// IsReadOnlyValue is an alias of IsServerAssigned for the write path.
func (r *Registry) IsReadOnlyValue(t Type) bool { return r.IsServerAssigned(t) }

// CanConvert reports whether a type change is on the conversion whitelist.
func (r *Registry) CanConvert(from, to Type) bool {
	if from == to {
		return true
	}
	registration, ok := r.Lookup(from)
	if !ok {
		return false
	}
	if !r.Exists(to) {
		return false
	}
	for _, candidate := range registration.Conversions {
		if candidate == to {
			return true
		}
	}
	return false
}

// ConvertValue converts one value from the source type to the target type.
// The caller loops over the records and rewrites the stored values.
func (r *Registry) ConvertValue(from Type, raw any, to Type, ctx ConvertContext) (any, error) {
	if !r.CanConvert(from, to) {
		return nil, ErrConversionNotAllowed
	}
	if from == to {
		return raw, nil
	}
	registration, ok := r.Lookup(from)
	if !ok {
		return nil, ErrUnknownType
	}
	if registration.ConvertValue == nil {
		return nil, ErrConversionNotAllowed
	}
	return registration.ConvertValue(raw, to, ctx)
}
