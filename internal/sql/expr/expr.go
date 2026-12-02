// Package expr implements typed scalar expressions: the layer between the
// parser's AST (internal/sql/ast) and the executor.
//
// Bind turns an ast.Expr into a typed Expr tree, resolving column
// references through a Scope, choosing operators and functions with
// PostgreSQL's type-resolution rules (exact match, implicit casts, preferred
// types, "unknown" string literals resolved by context) and inserting the
// casts they need. Coerce / CoerceToTarget / CoerceColumn / CoerceToBool
// apply PostgreSQL's implicit, assignment and explicit cast rules for the
// analyzer (INSERT/UPDATE targets, DEFAULT, CHECK, WHERE). Expr.Eval
// evaluates a bound tree against an input row with SQL three-valued logic.
// Fold pre-evaluates immutable constant subtrees for the planner.
//
// Type system notes (differences from PostgreSQL):
//
//   - There is no numeric type. Decimal constants (1.5, 1e3) and integer
//     constants too large for bigint are float8, and the numeric-only
//     operators/functions that matter for such constants (float8 % float8,
//     mod(float8, float8), round(float8, int)) are provided for float8.
//     round(float8) rounds half to even, as PostgreSQL's float8 round does
//     (PostgreSQL's round(2.5) is 3 only because 2.5 is numeric there).
//   - There is no interval, date or timestamptz type: timestamp supports
//     comparisons and casts only; now()/current_timestamp return a
//     timestamp (UTC) rather than timestamptz.
//   - text comparison is byte-wise (the "C" collation).
//   - '1' + '2' resolves to float8 + float8 (PostgreSQL reports "operator
//     is not unique" because it also has date/interval/... candidates).
//   - Integers in IN lists and CASE use the common type like PostgreSQL, but
//     IN does not split Var and non-Var list items.
//
// The tree is extensible: aggregates and subqueries (M8) are bound through
// optional Scope hooks (AggregateBinder, SubqueryBinder) and may return any
// node implementing Expr; without hooks the binder reports 0A000.
package expr

import (
	"time"

	"github.com/s1mp0l/s1mp0l-db/internal/types"
)

// Expr is a bound, typed scalar expression.
//
// Type returns the result type; types.Invalid means the pseudo-type
// "unknown" (an untyped string literal or NULL not yet resolved by
// context). Typmod returns the type modifier (varchar length) or -1.
//
// Eval computes the value for one input row. ctx must not be nil and must
// not be shared between goroutines evaluating concurrently. Errors carry
// PostgreSQL SQLSTATEs (errs.CodeOf).
//
// Children returns the direct sub-expressions, and WithChildren returns a
// shallow copy with them replaced (same length and order); together they
// let generic code (Walk, Fold, the planner) traverse and rewrite trees,
// including nodes defined outside this package.
type Expr interface {
	Type() types.ID
	Typmod() int32
	Eval(ctx *EvalContext, row []types.Datum) (types.Datum, error)
	Children() []Expr
	WithChildren(children []Expr) Expr
	// String renders the expression as SQL-like text (for EXPLAIN and
	// error messages); it is not guaranteed to re-parse.
	String() string
}

// EvalContext carries per-execution state for Eval.
type EvalContext struct {
	// Params holds the values of $1, $2, ... (Params[0] is $1).
	Params []types.Datum
	// TxnTimestamp is the start time of the current transaction, returned
	// by now(), current_timestamp and transaction_timestamp(). If zero,
	// the first call fixes it to the current time.
	TxnTimestamp time.Time
	// StmtTimestamp is the start time of the current statement
	// (statement_timestamp()); if zero, TxnTimestamp is used.
	StmtTimestamp time.Time

	caseValue types.Datum // value of the innermost simple CASE operand
}

// Volatility classifies functions as in PostgreSQL's provolatile.
type Volatility int

// Volatility classes.
const (
	// Immutable functions always return the same result for the same
	// arguments; calls with constant arguments may be folded.
	Immutable Volatility = iota
	// Stable functions return the same result within a statement (now()).
	Stable
	// Volatile functions may return different results on every call.
	Volatile
)

// Volatiler may be implemented by Expr nodes defined outside this package
// to tell Fold whether the node itself (not its children) is immutable.
// Nodes that don't implement it are never folded.
type Volatiler interface {
	Volatility() Volatility
}

// Walk calls fn for e and, if fn returns true, for each of its children
// recursively (pre-order).
func Walk(e Expr, fn func(Expr) bool) {
	if e == nil || !fn(e) {
		return
	}
	for _, c := range e.Children() {
		Walk(c, fn)
	}
}

// ---------------------------------------------------------------------------
// Leaves

// Const is a constant. A Const of type types.Invalid ("unknown") holds a
// text datum with the literal's source text, or NULL.
type Const struct {
	Value types.Datum
	Typ   types.ID
	Mod   int32
}

// NewConst returns a constant with the datum's own type and no typmod.
func NewConst(d types.Datum) *Const { return &Const{Value: d, Typ: d.Type(), Mod: types.NoTypmod} }

// ColumnVar reads column Index of the input row.
type ColumnVar struct {
	Index int
	Typ   types.ID
	Mod   int32
	Name  string // for String; may be qualified ("t.a")
}

// Param is a positional parameter $Number. A Param of unknown type
// (types.Invalid) whose type is fixed by context (e.g. $1 = intcol) gets
// that type; Eval then converts the supplied value (typically text from
// the client) to it with the type's input function.
type Param struct {
	Number int
	Typ    types.ID
	Mod    int32
}

// CaseTestExpr stands for the operand of a simple CASE inside its WHEN
// comparisons; it is only valid below the CaseExpr that sets it.
type CaseTestExpr struct {
	Typ types.ID
	Mod int32
}

// ---------------------------------------------------------------------------
// Operators and functions

// OpExpr applies a resolved operator. Args (1 for prefix, 2 for infix
// operators) already have the operator's input types.
type OpExpr struct {
	Op   *Operator
	Args []Expr
}

// FuncExpr calls a resolved built-in function. Args already have the
// function's parameter types (except for "any" parameters).
type FuncExpr struct {
	Fn   *Function
	Args []Expr
}

// BoolOpKind is AND, OR or NOT.
type BoolOpKind int

// Boolean operators.
const (
	AndOp BoolOpKind = iota
	OrOp
	NotOp
)

// BoolExpr is AND / OR over two or more boolean arguments, or NOT over
// one.
type BoolExpr struct {
	Op   BoolOpKind
	Args []Expr
}

// NullTest is Arg IS [NOT] NULL.
type NullTest struct {
	Arg Expr
	Not bool
}

// BoolTestKind is the predicate of a BooleanTest.
type BoolTestKind int

// Boolean tests.
const (
	IsTrue BoolTestKind = iota
	IsNotTrue
	IsFalse
	IsNotFalse
	IsUnknown
	IsNotUnknown
)

// BooleanTest is Arg IS [NOT] TRUE/FALSE/UNKNOWN; it never returns NULL.
type BooleanTest struct {
	Arg  Expr
	Test BoolTestKind
}

// Cast converts Arg to Typ/Mod. Context records the coercion context; it
// matters for varchar(n), where an explicit cast truncates and other
// contexts raise 22001 for non-space excess characters.
type Cast struct {
	Arg     Expr
	Typ     types.ID
	Mod     int32
	Context CoercionContext
}

// CaseWhen is one WHEN Cond THEN Result arm.
type CaseWhen struct {
	Cond   Expr
	Result Expr
}

// CaseExpr is CASE [Arg] WHEN ... THEN ... ELSE Else END. For a simple
// CASE, Arg is the operand and each Cond compares a CaseTestExpr with the
// WHEN value. Else is never nil (a NULL constant if omitted).
type CaseExpr struct {
	Arg   Expr
	Whens []CaseWhen
	Else  Expr
	Typ   types.ID
	Mod   int32
}

// CoalesceExpr returns its first non-NULL argument.
type CoalesceExpr struct {
	Args []Expr
	Typ  types.ID
	Mod  int32
}

// NullIfExpr is NULLIF(Args[0], Args[1]): NULL if the arguments are equal
// by Op, else Args[0].
type NullIfExpr struct {
	Op   *Operator
	Args []Expr
}

// MinMaxExpr is GREATEST / LEAST: the largest / smallest non-NULL
// argument, NULL if all are NULL.
type MinMaxExpr struct {
	Greatest bool
	Args     []Expr
	Typ      types.ID
	Mod      int32
}

// ScalarArrayOpExpr is Left op ANY (List) (UseOr, from IN) or
// Left op ALL (List) (from NOT IN with op <>).
type ScalarArrayOpExpr struct {
	Op    *Operator
	UseOr bool
	Left  Expr
	List  []Expr
}

// DistinctExpr is Args[0] IS [NOT] DISTINCT FROM Args[1], comparing with
// the equality operator Op; NULLs compare as ordinary values.
type DistinctExpr struct {
	Op   *Operator
	Args []Expr
	Not  bool
}

// LikeExpr is Arg [NOT] LIKE/ILIKE Pattern [ESCAPE Escape]. Escape is nil
// for the default escape character (backslash). The pattern is compiled
// once when Pattern and Escape are constants.
type LikeExpr struct {
	Arg             Expr
	Pattern         Expr
	Escape          Expr
	CaseInsensitive bool
	Not             bool

	compiled *likePattern
}

// ---------------------------------------------------------------------------
// Type / Typmod

func (e *Const) Type() types.ID             { return e.Typ }
func (e *Const) Typmod() int32              { return e.Mod }
func (e *ColumnVar) Type() types.ID         { return e.Typ }
func (e *ColumnVar) Typmod() int32          { return e.Mod }
func (e *Param) Type() types.ID             { return e.Typ }
func (e *Param) Typmod() int32              { return e.Mod }
func (e *CaseTestExpr) Type() types.ID      { return e.Typ }
func (e *CaseTestExpr) Typmod() int32       { return e.Mod }
func (e *OpExpr) Type() types.ID            { return e.Op.Result }
func (e *OpExpr) Typmod() int32             { return types.NoTypmod }
func (e *FuncExpr) Type() types.ID          { return e.Fn.Result }
func (e *FuncExpr) Typmod() int32           { return types.NoTypmod }
func (e *BoolExpr) Type() types.ID          { return types.Bool }
func (e *BoolExpr) Typmod() int32           { return types.NoTypmod }
func (e *NullTest) Type() types.ID          { return types.Bool }
func (e *NullTest) Typmod() int32           { return types.NoTypmod }
func (e *BooleanTest) Type() types.ID       { return types.Bool }
func (e *BooleanTest) Typmod() int32        { return types.NoTypmod }
func (e *Cast) Type() types.ID              { return e.Typ }
func (e *Cast) Typmod() int32               { return e.Mod }
func (e *CaseExpr) Type() types.ID          { return e.Typ }
func (e *CaseExpr) Typmod() int32           { return e.Mod }
func (e *CoalesceExpr) Type() types.ID      { return e.Typ }
func (e *CoalesceExpr) Typmod() int32       { return e.Mod }
func (e *NullIfExpr) Type() types.ID        { return e.Args[0].Type() }
func (e *NullIfExpr) Typmod() int32         { return e.Args[0].Typmod() }
func (e *MinMaxExpr) Type() types.ID        { return e.Typ }
func (e *MinMaxExpr) Typmod() int32         { return e.Mod }
func (e *ScalarArrayOpExpr) Type() types.ID { return types.Bool }
func (e *ScalarArrayOpExpr) Typmod() int32  { return types.NoTypmod }
func (e *DistinctExpr) Type() types.ID      { return types.Bool }
func (e *DistinctExpr) Typmod() int32       { return types.NoTypmod }
func (e *LikeExpr) Type() types.ID          { return types.Bool }
func (e *LikeExpr) Typmod() int32           { return types.NoTypmod }

// ---------------------------------------------------------------------------
// Children / WithChildren

func (e *Const) Children() []Expr                { return nil }
func (e *Const) WithChildren([]Expr) Expr        { return e }
func (e *ColumnVar) Children() []Expr            { return nil }
func (e *ColumnVar) WithChildren([]Expr) Expr    { return e }
func (e *Param) Children() []Expr                { return nil }
func (e *Param) WithChildren([]Expr) Expr        { return e }
func (e *CaseTestExpr) Children() []Expr         { return nil }
func (e *CaseTestExpr) WithChildren([]Expr) Expr { return e }

func (e *OpExpr) Children() []Expr { return e.Args }
func (e *OpExpr) WithChildren(c []Expr) Expr {
	n := *e
	n.Args = c
	return &n
}

func (e *FuncExpr) Children() []Expr { return e.Args }
func (e *FuncExpr) WithChildren(c []Expr) Expr {
	n := *e
	n.Args = c
	return &n
}

func (e *BoolExpr) Children() []Expr { return e.Args }
func (e *BoolExpr) WithChildren(c []Expr) Expr {
	n := *e
	n.Args = c
	return &n
}

func (e *NullTest) Children() []Expr { return []Expr{e.Arg} }
func (e *NullTest) WithChildren(c []Expr) Expr {
	n := *e
	n.Arg = c[0]
	return &n
}

func (e *BooleanTest) Children() []Expr { return []Expr{e.Arg} }
func (e *BooleanTest) WithChildren(c []Expr) Expr {
	n := *e
	n.Arg = c[0]
	return &n
}

func (e *Cast) Children() []Expr { return []Expr{e.Arg} }
func (e *Cast) WithChildren(c []Expr) Expr {
	n := *e
	n.Arg = c[0]
	return &n
}

// Children returns [Arg (if any), Cond1, Result1, ..., Else].
func (e *CaseExpr) Children() []Expr {
	c := make([]Expr, 0, 2*len(e.Whens)+2)
	if e.Arg != nil {
		c = append(c, e.Arg)
	}
	for _, w := range e.Whens {
		c = append(c, w.Cond, w.Result)
	}
	return append(c, e.Else)
}

func (e *CaseExpr) WithChildren(c []Expr) Expr {
	n := *e
	if e.Arg != nil {
		n.Arg, c = c[0], c[1:]
	}
	n.Whens = make([]CaseWhen, len(e.Whens))
	for i := range n.Whens {
		n.Whens[i] = CaseWhen{Cond: c[2*i], Result: c[2*i+1]}
	}
	n.Else = c[len(c)-1]
	return &n
}

func (e *CoalesceExpr) Children() []Expr { return e.Args }
func (e *CoalesceExpr) WithChildren(c []Expr) Expr {
	n := *e
	n.Args = c
	return &n
}

func (e *NullIfExpr) Children() []Expr { return e.Args }
func (e *NullIfExpr) WithChildren(c []Expr) Expr {
	n := *e
	n.Args = c
	return &n
}

func (e *MinMaxExpr) Children() []Expr { return e.Args }
func (e *MinMaxExpr) WithChildren(c []Expr) Expr {
	n := *e
	n.Args = c
	return &n
}

// Children returns [Left, List...].
func (e *ScalarArrayOpExpr) Children() []Expr {
	return append([]Expr{e.Left}, e.List...)
}

func (e *ScalarArrayOpExpr) WithChildren(c []Expr) Expr {
	n := *e
	n.Left = c[0]
	n.List = c[1:]
	return &n
}

func (e *DistinctExpr) Children() []Expr { return e.Args }
func (e *DistinctExpr) WithChildren(c []Expr) Expr {
	n := *e
	n.Args = c
	return &n
}

// Children returns [Arg, Pattern] or [Arg, Pattern, Escape].
func (e *LikeExpr) Children() []Expr {
	if e.Escape != nil {
		return []Expr{e.Arg, e.Pattern, e.Escape}
	}
	return []Expr{e.Arg, e.Pattern}
}

func (e *LikeExpr) WithChildren(c []Expr) Expr {
	n := *e
	n.Arg, n.Pattern = c[0], c[1]
	if len(c) > 2 {
		n.Escape = c[2]
	}
	n.compiled = nil
	n.precompile()
	return &n
}
