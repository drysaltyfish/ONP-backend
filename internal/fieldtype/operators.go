package fieldtype

// Filter and sort operators of the M1 field types. Ticket 08 accepts an
// operator only when the type registers it.
const (
	OpEq         = "eq"
	OpNeq        = "neq"
	OpContains   = "contains"
	OpStartsWith = "starts_with"
	OpEndsWith   = "ends_with"
	OpGt         = "gt"
	OpGte        = "gte"
	OpLt         = "lt"
	OpLte        = "lte"
	OpBetween    = "between"
	OpIsEmpty    = "is_empty"
	OpIsNotEmpty = "is_not_empty"
	OpHasMember  = "has_member"
	OpHasAny     = "has_any"
	OpHasAll     = "has_all"
)

// OperatorsByType is the documented operator matrix of the M1 types. The same
// slices are installed in the registry declarations.
var OperatorsByType = map[Type][]string{
	Text:         {OpEq, OpNeq, OpContains, OpStartsWith, OpEndsWith, OpIsEmpty, OpIsNotEmpty},
	Number:       {OpEq, OpNeq, OpGt, OpGte, OpLt, OpLte, OpBetween, OpIsEmpty, OpIsNotEmpty},
	SingleSelect: {OpEq, OpNeq, OpIsEmpty, OpIsNotEmpty},
	MultiSelect:  {OpHasMember, OpHasAny, OpHasAll, OpIsEmpty, OpIsNotEmpty},
	Date:         {OpEq, OpNeq, OpGt, OpGte, OpLt, OpLte, OpBetween, OpIsEmpty, OpIsNotEmpty},
	Checkbox:     {OpEq, OpNeq, OpIsEmpty, OpIsNotEmpty},
	User:         {OpHasMember, OpHasAny, OpIsEmpty, OpIsNotEmpty},
	Phone:        {OpEq, OpNeq, OpContains, OpStartsWith, OpEndsWith, OpIsEmpty, OpIsNotEmpty},
	URL:          {OpEq, OpNeq, OpContains, OpStartsWith, OpEndsWith, OpIsEmpty, OpIsNotEmpty},
	AutoNumber:   {OpEq, OpNeq, OpGt, OpGte, OpLt, OpLte, OpBetween, OpIsEmpty, OpIsNotEmpty},
	CreatedTime:  {OpEq, OpNeq, OpGt, OpGte, OpLt, OpLte, OpBetween, OpIsEmpty, OpIsNotEmpty},
	CreatedBy:    {OpEq, OpNeq, OpIsEmpty, OpIsNotEmpty},
	UpdatedTime:  {OpEq, OpNeq, OpGt, OpGte, OpLt, OpLte, OpBetween, OpIsEmpty, OpIsNotEmpty},
	UpdatedBy:    {OpEq, OpNeq, OpIsEmpty, OpIsNotEmpty},
}

// OpSet is the complete operator vocabulary of the M1 filter DSL.
var OpSet = []string{
	OpEq, OpNeq, OpContains, OpStartsWith, OpEndsWith,
	OpGt, OpGte, OpLt, OpLte, OpBetween,
	OpIsEmpty, OpIsNotEmpty, OpHasMember, OpHasAny, OpHasAll,
}
