// Package ast defines the abstract syntax tree produced by the SQL parser
// (internal/sql/parser), a deparser that prints any node back as canonical
// SQL (String), and a generic traversal (Walk, Inspect).
//
// Every node records the byte offset in the source text at which it starts
// (or, for operator expressions, the offset of the operator, as PostgreSQL
// does), so later phases can report errors with a position.
//
// Names are stored as they appear after lexical processing: unquoted
// identifiers folded to lower case, quoted identifiers verbatim.
package ast

// Node is implemented by every AST node.
type Node interface {
	// Pos returns the byte offset of the node in the source text.
	Pos() int
}

// Loc records a source position. It is embedded in every node.
type Loc struct {
	Offset int // byte offset in the source text
}

// Pos returns the byte offset.
func (l Loc) Pos() int { return l.Offset }

// Stmt is a SQL statement.
type Stmt interface {
	Node
	stmtNode()
}

// QueryStmt is a statement that produces rows: *SelectStmt, *ValuesStmt or
// *SetOpStmt. Queries also appear nested in other statements and
// expressions (INSERT ... SELECT, subqueries).
type QueryStmt interface {
	Stmt
	// Tail returns the ORDER BY / LIMIT / OFFSET clauses of the query.
	Tail() *QueryTail
}

// Expr is a value expression.
type Expr interface {
	Node
	exprNode()
}

// TableExpr is an item of a FROM list: *TableRef, *SubqueryRef or
// *JoinExpr.
type TableExpr interface {
	Node
	tableExprNode()
}

// ---------------------------------------------------------------------------
// Names and auxiliary nodes

// Ident is a single (column) name with its position.
type Ident struct {
	Loc
	Name string
}

// QualifiedName is a possibly schema- (and catalog-) qualified object name,
// e.g. a table name.
type QualifiedName struct {
	Loc
	Catalog string // empty unless written as catalog.schema.name
	Schema  string // empty if unqualified
	Name    string
}

// TypeName is a type as written in the source. Name is the lower-case type
// name with PostgreSQL's multi-word spellings normalised to a single space
// separated form, e.g. "integer", "int4", "double precision",
// "character varying", "timestamp without time zone",
// "timestamp with time zone". Use types.LookupName to resolve it.
type TypeName struct {
	Loc
	Schema    string  // e.g. "pg_catalog"; usually empty
	Name      string  // see above
	Mods      []int64 // type modifiers, e.g. varchar(10) -> [10], numeric(10,2) -> [10 2]
	ArrayDims int     // number of [] suffixes (arrays are not supported by the engine)
}

// Alias is a table alias with optional column aliases: AS name (c1, c2).
type Alias struct {
	Loc
	Name    string
	Columns []*Ident
}

// ResultTarget is one item of a SELECT list or RETURNING list.
type ResultTarget struct {
	Loc
	Expr  Expr   // *Star for "*" or "t.*"
	Alias string // "" if none
}

// SortDir is an ORDER BY direction.
type SortDir int

// Sort directions.
const (
	SortDefault SortDir = iota
	SortAsc
	SortDesc
)

// NullsOrder is an ORDER BY NULLS FIRST/LAST option.
type NullsOrder int

// NULLS orderings.
const (
	NullsDefault NullsOrder = iota
	NullsFirst
	NullsLast
)

// OrderItem is one ORDER BY item.
type OrderItem struct {
	Loc
	Expr  Expr
	Dir   SortDir
	Nulls NullsOrder
}

// QueryTail holds the clauses that may follow any query expression. It is
// embedded in *SelectStmt, *ValuesStmt and *SetOpStmt.
type QueryTail struct {
	OrderBy []*OrderItem
	Limit   Expr // nil if absent or LIMIT ALL
	Offset  Expr // nil if absent
}

// Tail returns t itself.
func (t *QueryTail) Tail() *QueryTail { return t }

// LockStrength is the strength of a SELECT ... FOR locking clause.
type LockStrength int

// Row lock strengths.
const (
	ForUpdate LockStrength = iota
	ForNoKeyUpdate
	ForShare
	ForKeyShare
)

// LockWait is the waiting policy of a locking clause.
type LockWait int

// Lock wait policies.
const (
	LockWaitBlock LockWait = iota
	LockWaitNowait
	LockWaitSkipLocked
)

// LockingClause is FOR UPDATE / NO KEY UPDATE / SHARE / KEY SHARE
// [OF tables] [NOWAIT | SKIP LOCKED].
type LockingClause struct {
	Loc
	Strength LockStrength
	Tables   []*QualifiedName
	Wait     LockWait
}

// ---------------------------------------------------------------------------
// Queries

// SelectStmt is a simple SELECT.
type SelectStmt struct {
	Loc
	Distinct   bool
	DistinctOn []Expr // DISTINCT ON (...); implies Distinct
	Targets    []*ResultTarget
	From       []TableExpr
	Where      Expr
	GroupBy    []Expr
	Having     Expr
	QueryTail
	Locking []*LockingClause
}

// ValuesStmt is VALUES (...), (...). Rows may contain *DefaultExpr items
// (only meaningful as the source of an INSERT).
type ValuesStmt struct {
	Loc
	Rows [][]Expr
	QueryTail
}

// SetOp is a set operation kind.
type SetOp int

// Set operations.
const (
	Union SetOp = iota
	Intersect
	Except
)

// SetOpStmt is Left UNION/INTERSECT/EXCEPT [ALL] Right.
type SetOpStmt struct {
	Loc
	Op          SetOp
	All         bool
	Left, Right QueryStmt
	QueryTail
}

// ---------------------------------------------------------------------------
// FROM items

// TableRef is a table name in FROM.
type TableRef struct {
	Loc
	Name  *QualifiedName
	Alias *Alias // nil if none
}

// SubqueryRef is a parenthesised query in FROM.
type SubqueryRef struct {
	Loc
	Lateral bool
	Query   QueryStmt
	Alias   *Alias // nil if none (allowed since PostgreSQL 16)
}

// JoinType is the kind of a join.
type JoinType int

// Join types.
const (
	JoinInner JoinType = iota
	JoinLeft
	JoinRight
	JoinFull
	JoinCross
)

// JoinExpr is Left [NATURAL] <type> JOIN Right [ON On | USING (Using)].
type JoinExpr struct {
	Loc
	Type        JoinType
	Natural     bool
	Left, Right TableExpr
	On          Expr     // nil for CROSS, NATURAL and USING joins
	Using       []*Ident // nil unless USING
}

// ---------------------------------------------------------------------------
// DDL

// ConstraintKind identifies a column or table constraint.
type ConstraintKind int

// Constraint kinds.
const (
	ConstraintNotNull ConstraintKind = iota
	ConstraintNull
	ConstraintDefault
	ConstraintCheck
	ConstraintPrimaryKey
	ConstraintUnique
)

// Constraint is a column constraint (Columns empty) or a table constraint.
type Constraint struct {
	Loc
	Name      string // CONSTRAINT name; "" if unnamed
	Kind      ConstraintKind
	Expr      Expr     // DEFAULT and CHECK
	Columns   []*Ident // PRIMARY KEY / UNIQUE table constraints
	NoInherit bool     // CHECK ... NO INHERIT
}

// ColumnDef is a column definition in CREATE TABLE.
type ColumnDef struct {
	Loc
	Name        string
	Type        *TypeName
	Constraints []*Constraint
}

// CreateTableStmt is CREATE TABLE.
type CreateTableStmt struct {
	Loc
	IfNotExists bool
	Table       *QualifiedName
	Columns     []*ColumnDef
	Constraints []*Constraint // table constraints
}

// DropBehavior is CASCADE / RESTRICT.
type DropBehavior int

// Drop behaviours.
const (
	DropDefault DropBehavior = iota // RESTRICT semantics
	DropRestrict
	DropCascade
)

// DropTableStmt is DROP TABLE.
type DropTableStmt struct {
	Loc
	IfExists bool
	Tables   []*QualifiedName
	Behavior DropBehavior
}

// IndexElem is a key column of CREATE INDEX: a column name (Expr nil) or
// an expression (not supported by the engine), with ordering options.
type IndexElem struct {
	Loc
	Column string // column name ("" for an expression)
	Expr   Expr   // expression key (parenthesized expression or function call)
	Dir    SortDir
	Nulls  NullsOrder
}

// CreateIndexStmt is CREATE [UNIQUE] INDEX.
type CreateIndexStmt struct {
	Loc
	Unique       bool
	Concurrently bool
	IfNotExists  bool
	Name         string // "" = generated
	Table        *QualifiedName
	Method       string // USING method ("" = btree), lower case
	Columns      []*IndexElem
}

// DropIndexStmt is DROP INDEX.
type DropIndexStmt struct {
	Loc
	Concurrently bool
	IfExists     bool
	Indexes      []*QualifiedName
	Behavior     DropBehavior
}

// ---------------------------------------------------------------------------
// DML

// InsertStmt is INSERT INTO.
type InsertStmt struct {
	Loc
	Table     *QualifiedName
	Alias     string
	Columns   []*Ident
	Source    QueryStmt // nil for DEFAULT VALUES
	Returning []*ResultTarget
}

// SetClause is "column = value" in UPDATE. Value may be *DefaultExpr.
type SetClause struct {
	Loc
	Column *Ident
	Value  Expr
}

// UpdateStmt is UPDATE.
type UpdateStmt struct {
	Loc
	Table     *QualifiedName
	Alias     string
	Set       []*SetClause
	From      []TableExpr
	Where     Expr
	Returning []*ResultTarget
}

// DeleteStmt is DELETE FROM.
type DeleteStmt struct {
	Loc
	Table     *QualifiedName
	Alias     string
	Using     []TableExpr
	Where     Expr
	Returning []*ResultTarget
}

// ---------------------------------------------------------------------------
// Transactions and utility statements

// IsolationLevel is a transaction isolation level.
type IsolationLevel int

// Isolation levels.
const (
	IsolationDefault IsolationLevel = iota // not specified
	ReadUncommitted
	ReadCommitted
	RepeatableRead
	Serializable
)

// AccessMode is READ ONLY / READ WRITE.
type AccessMode int

// Access modes.
const (
	AccessDefault AccessMode = iota
	AccessReadWrite
	AccessReadOnly
)

// DeferrableMode is [NOT] DEFERRABLE.
type DeferrableMode int

// Deferrable modes.
const (
	DeferrableDefault DeferrableMode = iota
	Deferrable
	NotDeferrable
)

// TransactionModes are the options of BEGIN / START TRANSACTION / SET
// TRANSACTION. Zero values mean "not specified".
type TransactionModes struct {
	Isolation  IsolationLevel
	Access     AccessMode
	Deferrable DeferrableMode
}

// BeginStmt is BEGIN [WORK|TRANSACTION] or START TRANSACTION.
type BeginStmt struct {
	Loc
	Start bool // written as START TRANSACTION
	Modes TransactionModes
}

// CommitStmt is COMMIT or END.
type CommitStmt struct {
	Loc
	Chain bool // AND CHAIN
}

// RollbackStmt is ROLLBACK or ABORT.
type RollbackStmt struct {
	Loc
	Chain bool // AND CHAIN
}

// SavepointStmt is SAVEPOINT name.
type SavepointStmt struct {
	Loc
	Name string
}

// ReleaseSavepointStmt is RELEASE [SAVEPOINT] name.
type ReleaseSavepointStmt struct {
	Loc
	Name string
}

// RollbackToSavepointStmt is ROLLBACK [WORK|TRANSACTION] TO [SAVEPOINT] name.
type RollbackToSavepointStmt struct {
	Loc
	Name string
}

// SetTransactionStmt is SET TRANSACTION modes.
type SetTransactionStmt struct {
	Loc
	Modes TransactionModes
}

// SetStmt is SET [SESSION|LOCAL] name {TO|=} value[, ...] | DEFAULT.
// SET TIME ZONE x is represented with Name "timezone".
type SetStmt struct {
	Loc
	Local   bool
	Name    string // lower case, dotted for custom settings ("a.b")
	Values  []Expr // *StringLit (also for bare words and TRUE/FALSE/ON), *IntegerLit or *NumericLit
	Default bool   // TO DEFAULT / TIME ZONE LOCAL / TIME ZONE DEFAULT
}

// ResetStmt is RESET name | RESET ALL.
type ResetStmt struct {
	Loc
	Name string // "all" for RESET ALL
}

// ShowStmt is SHOW name. SHOW ALL has Name "all", SHOW TIME ZONE
// "timezone", SHOW TRANSACTION ISOLATION LEVEL "transaction_isolation".
type ShowStmt struct {
	Loc
	Name string
}

// DeallocateStmt is DEALLOCATE [PREPARE] {name | ALL}.
type DeallocateStmt struct {
	Loc
	Name string // "" with All
	All  bool
}

// DiscardStmt is DISCARD {ALL | PLANS | SEQUENCES | TEMP | TEMPORARY}.
type DiscardStmt struct {
	Loc
	Target string // "all", "plans", "sequences" or "temp"
}

// ExplainOption is one EXPLAIN option, e.g. ANALYZE or COSTS false.
type ExplainOption struct {
	Loc
	Name  string // lower case
	Value string // "" if no value was given
}

// ExplainStmt is EXPLAIN [ANALYZE] [VERBOSE] stmt or EXPLAIN (options) stmt.
// The old-style keywords are recorded as options "analyze"/"verbose".
type ExplainStmt struct {
	Loc
	Options []*ExplainOption
	Stmt    Stmt
}

// Option returns the value of the named option and whether it is present.
func (e *ExplainStmt) Option(name string) (value string, ok bool) {
	for _, o := range e.Options {
		if o.Name == name {
			value, ok = o.Value, true
		}
	}
	return value, ok
}

// ---------------------------------------------------------------------------
// Expressions

// IntegerLit is an integer constant that fits in int64. Following
// PostgreSQL, a constant is int4 if it fits in 32 bits, else int8; larger
// integers are NumericLit. A minus sign directly applied to a constant is
// folded into it.
type IntegerLit struct {
	Loc
	Value int64
}

// NumericLit is a numeric constant with a decimal point or exponent, or an
// integer too large for int64. Text is the source spelling (possibly with a
// folded leading '-').
type NumericLit struct {
	Loc
	Text string
}

// StringLit is a string constant (after escape processing).
type StringLit struct {
	Loc
	Value string
}

// BoolLit is TRUE or FALSE.
type BoolLit struct {
	Loc
	Value bool
}

// NullLit is NULL.
type NullLit struct {
	Loc
}

// ParamRef is a positional parameter $n.
type ParamRef struct {
	Loc
	Number int
}

// DefaultExpr is the DEFAULT keyword in an INSERT VALUES row or UPDATE SET.
type DefaultExpr struct {
	Loc
}

// ColumnRef is a possibly qualified column reference.
type ColumnRef struct {
	Loc
	Schema string
	Table  string
	Column string
}

// Star is "*" or "t.*" in a target list.
type Star struct {
	Loc
	Schema string
	Table  string // "" for an unqualified *
}

// UnaryExpr is a prefix operator: - x, + x, or another prefix operator
// such as ~ x.
type UnaryExpr struct {
	Loc
	Op      string
	Operand Expr
}

// BinaryExpr is an infix operator expression: arithmetic (+ - * / % ^),
// comparison (= <> < > <= >=; != is normalised to <>), || and any other
// operator symbol (which the analyzer may reject).
type BinaryExpr struct {
	Loc
	Op          string
	Left, Right Expr
}

// BoolOp is AND or OR.
type BoolOp int

// Boolean operators.
const (
	And BoolOp = iota
	Or
)

// BoolExpr is Left AND/OR Right.
type BoolExpr struct {
	Loc
	Op          BoolOp
	Left, Right Expr
}

// NotExpr is NOT Operand.
type NotExpr struct {
	Loc
	Operand Expr
}

// IsTest is the predicate of an IS expression.
type IsTest int

// IS predicates.
const (
	IsNull IsTest = iota
	IsTrue
	IsFalse
	IsUnknown
)

// IsExpr is Expr IS [NOT] NULL/TRUE/FALSE/UNKNOWN (also ISNULL/NOTNULL).
type IsExpr struct {
	Loc
	Expr Expr
	Not  bool
	Test IsTest
}

// DistinctFromExpr is Left IS [NOT] DISTINCT FROM Right.
type DistinctFromExpr struct {
	Loc
	Not         bool
	Left, Right Expr
}

// BetweenExpr is Expr [NOT] BETWEEN [SYMMETRIC] Low AND High.
type BetweenExpr struct {
	Loc
	Expr      Expr
	Not       bool
	Symmetric bool
	Low, High Expr
}

// InExpr is Expr [NOT] IN (List) or Expr [NOT] IN (Query); exactly one of
// List and Query is set.
type InExpr struct {
	Loc
	Expr  Expr
	Not   bool
	List  []Expr
	Query QueryStmt
}

// LikeExpr is Expr [NOT] LIKE/ILIKE Pattern [ESCAPE Escape].
type LikeExpr struct {
	Loc
	Expr            Expr
	Not             bool
	CaseInsensitive bool // ILIKE
	Pattern         Expr
	Escape          Expr // nil if absent
}

// Quantifier is ANY (also written SOME) or ALL.
type Quantifier int

// Quantifiers.
const (
	QuantAny Quantifier = iota
	QuantAll
)

// QuantifiedExpr is Left op ANY/ALL (Query).
type QuantifiedExpr struct {
	Loc
	Op         string
	Quantifier Quantifier
	Left       Expr
	Query      QueryStmt
}

// ExistsExpr is EXISTS (Query).
type ExistsExpr struct {
	Loc
	Query QueryStmt
}

// SubqueryExpr is a scalar subquery (Query).
type SubqueryExpr struct {
	Loc
	Query QueryStmt
}

// When is one WHEN Cond THEN Result arm of a CASE.
type When struct {
	Loc
	Cond   Expr
	Result Expr
}

// CaseExpr is CASE [Operand] WHEN ... THEN ... [ELSE Else] END. Operand is
// nil for a searched CASE.
type CaseExpr struct {
	Loc
	Operand Expr
	Whens   []*When
	Else    Expr
}

// CastSyntax records how a cast was written (for deparsing).
type CastSyntax int

// Cast spellings.
const (
	CastColons   CastSyntax = iota // expr::type
	CastFunction                   // CAST(expr AS type)
	CastPrefix                     // type 'literal'
)

// CastExpr is a type cast.
type CastExpr struct {
	Loc
	Expr   Expr
	Type   *TypeName
	Syntax CastSyntax
}

// FuncCall is a function call, including aggregate calls such as count(*)
// and count(DISTINCT x).
type FuncCall struct {
	Loc
	Schema   string
	Name     string
	Args     []Expr
	Star     bool // f(*)
	Distinct bool // f(DISTINCT ...)
}

// CoalesceExpr is COALESCE(args).
type CoalesceExpr struct {
	Loc
	Args []Expr
}

// NullIfExpr is NULLIF(Left, Right).
type NullIfExpr struct {
	Loc
	Left, Right Expr
}

// MinMaxOp is GREATEST or LEAST.
type MinMaxOp int

// GREATEST / LEAST.
const (
	Greatest MinMaxOp = iota
	Least
)

// MinMaxExpr is GREATEST(args) or LEAST(args).
type MinMaxExpr struct {
	Loc
	Op   MinMaxOp
	Args []Expr
}

// SQLValueFunc is one of the special niladic functions written without
// parentheses: current_date, current_time, current_timestamp, localtime,
// localtimestamp, current_user, current_role, session_user, user,
// current_catalog, current_schema.
type SQLValueFunc struct {
	Loc
	Name      string // lower case
	Precision int    // e.g. current_timestamp(3); -1 if not given
}

// ---------------------------------------------------------------------------
// Marker methods

func (*SelectStmt) stmtNode()              {}
func (*ValuesStmt) stmtNode()              {}
func (*SetOpStmt) stmtNode()               {}
func (*CreateTableStmt) stmtNode()         {}
func (*DropTableStmt) stmtNode()           {}
func (*CreateIndexStmt) stmtNode()         {}
func (*DropIndexStmt) stmtNode()           {}
func (*InsertStmt) stmtNode()              {}
func (*UpdateStmt) stmtNode()              {}
func (*DeleteStmt) stmtNode()              {}
func (*BeginStmt) stmtNode()               {}
func (*CommitStmt) stmtNode()              {}
func (*RollbackStmt) stmtNode()            {}
func (*SavepointStmt) stmtNode()           {}
func (*ReleaseSavepointStmt) stmtNode()    {}
func (*RollbackToSavepointStmt) stmtNode() {}
func (*SetTransactionStmt) stmtNode()      {}
func (*SetStmt) stmtNode()                 {}
func (*ResetStmt) stmtNode()               {}
func (*ShowStmt) stmtNode()                {}
func (*ExplainStmt) stmtNode()             {}
func (*DeallocateStmt) stmtNode()          {}
func (*DiscardStmt) stmtNode()             {}

func (*TableRef) tableExprNode()    {}
func (*SubqueryRef) tableExprNode() {}
func (*JoinExpr) tableExprNode()    {}

func (*IntegerLit) exprNode()       {}
func (*NumericLit) exprNode()       {}
func (*StringLit) exprNode()        {}
func (*BoolLit) exprNode()          {}
func (*NullLit) exprNode()          {}
func (*ParamRef) exprNode()         {}
func (*DefaultExpr) exprNode()      {}
func (*ColumnRef) exprNode()        {}
func (*Star) exprNode()             {}
func (*UnaryExpr) exprNode()        {}
func (*BinaryExpr) exprNode()       {}
func (*BoolExpr) exprNode()         {}
func (*NotExpr) exprNode()          {}
func (*IsExpr) exprNode()           {}
func (*DistinctFromExpr) exprNode() {}
func (*BetweenExpr) exprNode()      {}
func (*InExpr) exprNode()           {}
func (*LikeExpr) exprNode()         {}
func (*QuantifiedExpr) exprNode()   {}
func (*ExistsExpr) exprNode()       {}
func (*SubqueryExpr) exprNode()     {}
func (*CaseExpr) exprNode()         {}
func (*CastExpr) exprNode()         {}
func (*FuncCall) exprNode()         {}
func (*CoalesceExpr) exprNode()     {}
func (*NullIfExpr) exprNode()       {}
func (*MinMaxExpr) exprNode()       {}
func (*SQLValueFunc) exprNode()     {}
