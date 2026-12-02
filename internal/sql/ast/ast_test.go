package ast

import (
	"strings"
	"testing"
)

func TestQuoteIdent(t *testing.T) {
	tests := []struct{ in, out string }{
		{"a", "a"},
		{"abc_1", "abc_1"},
		{"_x", "_x"},
		{"A", `"A"`},
		{"1a", `"1a"`},
		{"a b", `"a b"`},
		{`a"b`, `"a""b"`},
		{"é", `"é"`},
		{"", `""`},
		{"select", `"select"`},     // reserved
		{"int", `"int"`},           // column-name keyword
		{"left", `"left"`},         // type/function-name keyword
		{"isolation", "isolation"}, // unreserved keywords need no quotes
	}
	for _, tt := range tests {
		if got := QuoteIdent(tt.in); got != tt.out {
			t.Errorf("QuoteIdent(%q) = %s, want %s", tt.in, got, tt.out)
		}
	}
}

func TestQuoteString(t *testing.T) {
	if got := QuoteString(`it's a \ test`); got != `'it''s a \ test'` {
		t.Errorf("QuoteString = %s", got)
	}
}

func TestLookupKeyword(t *testing.T) {
	for w, want := range map[string]KeywordCategory{
		"select": ReservedKeyword, "join": TypeFuncNameKeyword, "integer": ColNameKeyword,
		"transaction": UnreservedKeyword, "foo": NotKeyword, "SELECT": NotKeyword,
	} {
		if got := LookupKeyword(w); got != want {
			t.Errorf("LookupKeyword(%q) = %d, want %d", w, got, want)
		}
	}
}

// TestStringBuiltTree deparses a hand-built tree, as the catalog does for
// stored DEFAULT and CHECK expressions.
func TestStringBuiltTree(t *testing.T) {
	e := &BoolExpr{
		Op: And,
		Left: &BinaryExpr{Op: ">", Left: &ColumnRef{Column: "Price"},
			Right: &IntegerLit{Value: -1}},
		Right: &NotExpr{Operand: &IsExpr{Expr: &ColumnRef{Table: "t", Column: "from"}, Test: IsNull}},
	}
	want := `(("Price" > -1) AND (NOT (t."from" IS NULL)))`
	if got := String(e); got != want {
		t.Errorf("String = %s, want %s", got, want)
	}

	c := &CastExpr{Expr: &IntegerLit{Value: -5}, Type: &TypeName{Name: "bigint"}, Syntax: CastColons}
	if got := String(c); got != "(-5)::bigint" {
		t.Errorf("String(cast) = %s", got)
	}
	ts := &CastExpr{Expr: &StringLit{Value: "2024-01-01"},
		Type: &TypeName{Name: "timestamp without time zone", Mods: []int64{3}}, Syntax: CastPrefix}
	if got := String(ts); got != "timestamp(3) without time zone '2024-01-01'" {
		t.Errorf("String(typed literal) = %s", got)
	}
	tn := &TypeName{Name: "MyType"}
	if got := String(tn); got != `"MyType"` {
		t.Errorf("String(type) = %s", got)
	}
}

type countVisitor struct {
	enter, leave int
	kinds        []string
}

func (v *countVisitor) Visit(n Node) Visitor {
	if n == nil {
		v.leave++
		return nil
	}
	v.enter++
	switch n.(type) {
	case *SelectStmt:
		v.kinds = append(v.kinds, "select")
	case *ColumnRef:
		v.kinds = append(v.kinds, "col")
	case *IntegerLit:
		v.kinds = append(v.kinds, "int")
	}
	return v
}

func TestWalkVisitor(t *testing.T) {
	sel := &SelectStmt{
		Targets: []*ResultTarget{{Expr: &ColumnRef{Column: "a"}}},
		From:    []TableExpr{&TableRef{Name: &QualifiedName{Name: "t"}}},
		Where: &InExpr{Expr: &ColumnRef{Column: "b"}, Query: &SelectStmt{
			Targets: []*ResultTarget{{Expr: &IntegerLit{Value: 1}}},
		}},
	}
	v := &countVisitor{}
	Walk(v, sel)
	if v.enter != v.leave {
		t.Errorf("enter %d != leave %d", v.enter, v.leave)
	}
	if got := strings.Join(v.kinds, " "); got != "select col col select int" {
		t.Errorf("visit order %q", got)
	}
}
