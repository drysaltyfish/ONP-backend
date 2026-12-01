// Package fieldtype is the field type registry of the data model. It owns the
// declaration of every field type: its property schema and defaults, value
// normalization, comparability and operators, index strategy, and the
// primary/unique rules. Ticket 07 normalizes record values with it, ticket 08
// reads operators and comparability from it, and ticket 11 registers the link
// type through the registration list of its own slice.
//
// A registry is built once, by the composition root, and is immutable
// afterwards: there is no process-wide mutable entry point and no late
// registration, so every slice normalizes values and builds indexes from the
// same declarations. See docs/adr/0014-strategy-and-enforcement-in-one-layer.md.
package fieldtype

import (
	"errors"
	"sync/atomic"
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

// IndexSpec is the expression-index strategy of one field type. It is part of
// the type declaration, not of the data layer: the slice that adds a field
// type decides how the type is indexed, and data/index.go only renders the
// spec into DDL.
type IndexSpec struct {
	// Kind selects the index family; IndexNone declares no value index at all.
	Kind IndexKind
	// Grouped adds the aggregate group index of migration 0012. It is a btree
	// on the whole JSON value, which a grouped read scans in order; a type
	// whose cells can be very long (text) or that already carries a GIN index
	// for its membership filters leaves it off.
	Grouped bool
}

// Registration declares one field type. The function fields are the extension
// points; a new type registers a complete declaration instead of changing a
// switch somewhere else.
type Registration struct {
	Type  Type
	Label string
	Kind  ValueKind
	// Index is the expression-index strategy of the type; IndexNone means the
	// data layer creates no index for it.
	Index IndexSpec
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

// Registry is the field type registry. It is built by New and immutable
// afterwards, so it is safe for concurrent use without a lock and every slice
// that receives one sees the same declarations.
type Registry struct {
	byType map[Type]Registration
	order  []Type
}

// New builds a registry from the given declarations. A duplicate type, a
// declaration without its normalizers or an unknown index kind is a
// composition error: the registry refuses to start instead of silently
// letting one declaration win.
func New(registrations ...Registration) (*Registry, error) {
	r := &Registry{byType: make(map[Type]Registration, len(registrations)), order: make([]Type, 0, len(registrations))}
	for _, registration := range registrations {
		if err := validateRegistration(registration); err != nil {
			return nil, err
		}
		if _, exists := r.byType[registration.Type]; exists {
			return nil, errors.New("field type already registered: " + string(registration.Type))
		}
		if registration.Default == nil {
			registration.Default = map[string]any{}
		}
		if registration.Index.Kind == "" {
			// The zero spec means "no index"; spelling it out keeps every
			// reader from having to treat the empty kind as a special case.
			registration.Index.Kind = IndexNone
		}
		r.byType[registration.Type] = registration
		r.order = append(r.order, registration.Type)
	}
	return r, nil
}

func validateRegistration(registration Registration) error {
	if registration.Type == "" {
		return errors.New("field type is required")
	}
	if registration.NormalizeProperty == nil {
		return errors.New("field type " + string(registration.Type) + " has no property normalizer")
	}
	if registration.NormalizeValue == nil {
		return errors.New("field type " + string(registration.Type) + " has no value normalizer")
	}
	switch registration.Index.Kind {
	case "", IndexNone, IndexBTreeText, IndexBTreeNumber, IndexBTreeDate, IndexGIN:
	default:
		return errors.New("field type " + string(registration.Type) + " has an unknown index kind: " + string(registration.Index.Kind))
	}
	return nil
}

// M1Registrations returns the declarations of the fourteen M1 types in
// presentation order. Composition appends the declarations of the slices that
// add field types (link) and builds the one registry of the process with New.
func M1Registrations() []Registration { return m1Registrations() }

// M1 returns a registry with the fourteen M1 field types registered. It panics
// when the built-in table is invalid, which that table cannot be at run time.
func M1() *Registry {
	r, err := New(m1Registrations()...)
	if err != nil {
		panic(err)
	}
	return r
}

// Require returns reg, or panics when it is nil. Constructors use it to state
// that the registry is a required dependency: a composition that forgets it
// fails while the graph is built, not on the first request that reads a field.
func Require(reg *Registry) *Registry {
	if reg == nil {
		panic("fieldtype: a registry is required")
	}
	return reg
}

// defaultRegistry is the transitional process registry. Ticket 06 phase 2
// deletes it together with Default and SetDefault: the io encoder files that
// still call them are owned by ticket 05 and are migrated once its rewrite
// lands. Every other caller takes the registry from its Deps.
var defaultRegistry atomic.Pointer[Registry]

// SetDefault installs the composed registry as the process default. The
// composition root calls it once, right after New. Transitional; see
// defaultRegistry.
func SetDefault(reg *Registry) { defaultRegistry.Store(Require(reg)) }

// Default returns the process-wide registry: the one the composition installed,
// or the M1 registry when nothing was installed. Transitional; see
// defaultRegistry. New code takes the registry from its Deps instead.
func Default() *Registry {
	if reg := defaultRegistry.Load(); reg != nil {
		return reg
	}
	return M1()
}

// Lookup returns one declaration.
func (r *Registry) Lookup(t Type) (Registration, bool) {
	registration, ok := r.byType[t]
	return registration, ok
}

// Exists reports whether a type is registered.
func (r *Registry) Exists(t Type) bool {
	_, ok := r.byType[t]
	return ok
}

// Types lists the registered types in registration order.
func (r *Registry) Types() []Type {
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

// IndexSpec returns the expression-index strategy of a type. A type that is
// not registered declares no index.
func (r *Registry) IndexSpec(t Type) IndexSpec {
	if registration, ok := r.Lookup(t); ok {
		return registration.Index
	}
	return IndexSpec{}
}

// IndexKind returns the index family of a type; IndexNone means no value index.
// A type that is not registered declares no index, like a type whose spec is
// empty.
func (r *Registry) IndexKind(t Type) IndexKind {
	if kind := r.IndexSpec(t).Kind; kind != "" {
		return kind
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
