package expr

import (
	"github.com/s1mp0l/s1mp0l-db/internal/sql/ast"
	"github.com/s1mp0l/s1mp0l-db/internal/types"
)

// ScopeColumn is one column visible in a TableScope.
type ScopeColumn struct {
	Schema string // optional; matched against schema-qualified references
	Table  string // table name or alias; "" for columns without one
	Name   string
	Type   types.ID
	Typmod int32
}

// TableScope is a simple Scope over a flat list of columns (the input row
// is the concatenation of the FROM items' columns, Columns[i] at index i)
// and a list of parameter types. Unknown parameter types are inferred
// from context (Param.Typ after binding).
type TableScope struct {
	Columns []ScopeColumn
	Params  []types.ID
}

// ResolveColumn implements Scope with PostgreSQL's messages.
func (s *TableScope) ResolveColumn(ref *ast.ColumnRef) (ColumnInfo, error) {
	found := -1
	tableSeen := false
	for i, c := range s.Columns {
		if ref.Table != "" {
			if c.Table != ref.Table || (ref.Schema != "" && c.Schema != "" && c.Schema != ref.Schema) {
				continue
			}
			tableSeen = true
		}
		if c.Name != ref.Column {
			continue
		}
		if found >= 0 {
			return ColumnInfo{}, ErrAmbiguousColumn(ref)
		}
		found = i
	}
	if found < 0 {
		if ref.Table != "" && !tableSeen {
			return ColumnInfo{}, errorf(CodeUndefinedTable, "missing FROM-clause entry for table \"%s\"", ref.Table)
		}
		return ColumnInfo{}, ErrUndefinedColumn(ref)
	}
	c := s.Columns[found]
	name := c.Name
	if ref.Table != "" {
		name = ref.Table + "." + c.Name
	}
	return ColumnInfo{Index: found, Type: c.Type, Typmod: c.Typmod, Name: name}, nil
}

// ParamType implements Scope.
func (s *TableScope) ParamType(n int) (types.ID, int32, error) {
	if n < 1 || n > len(s.Params) {
		return 0, 0, errorf(CodeUndefinedParameter, "there is no parameter $%d", n)
	}
	return s.Params[n-1], types.NoTypmod, nil
}

// ErrUndefinedColumn returns PostgreSQL's 42703 error for ref:
// `column "x" does not exist` or `column t.x does not exist`.
func ErrUndefinedColumn(ref *ast.ColumnRef) error {
	if ref.Table == "" {
		return errorf(CodeUndefinedColumn, "column \"%s\" does not exist", ref.Column)
	}
	name := ref.Table + "." + ref.Column
	if ref.Schema != "" {
		name = ref.Schema + "." + name
	}
	return errorf(CodeUndefinedColumn, "column %s does not exist", name)
}

// ErrAmbiguousColumn returns PostgreSQL's 42702 error for ref:
// `column reference "x" is ambiguous`.
func ErrAmbiguousColumn(ref *ast.ColumnRef) error {
	name := ref.Column
	if ref.Table != "" {
		name = ref.Table + "." + name
	}
	return errorf(CodeAmbiguousColumn, "column reference \"%s\" is ambiguous", name)
}
