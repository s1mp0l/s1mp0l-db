package ast

import (
	"strconv"
	"strings"
)

// String prints n as canonical SQL that the parser accepts and that parses
// back to an equivalent tree (equal up to source positions).
//
// Keywords are upper case, identifiers are quoted only when necessary, and
// every operator expression (arithmetic, comparison, AND/OR/NOT, IS,
// BETWEEN, IN, LIKE, ...) is wrapped in parentheses, so the output never
// depends on operator precedence — the same convention PostgreSQL uses
// when it prints stored expressions, e.g. "((a > 0) AND (b IS NOT NULL))".
// This makes String suitable for storing DEFAULT and CHECK expressions in
// the catalog.
func String(n Node) string {
	var p printer
	p.node(n)
	return p.b.String()
}

type printer struct {
	b strings.Builder
}

func (p *printer) s(parts ...string) {
	for _, s := range parts {
		p.b.WriteString(s)
	}
}

func (p *printer) ident(name string) { p.s(QuoteIdent(name)) }

func (p *printer) node(n Node) {
	switch n := n.(type) {
	case nil:
	case Stmt:
		p.stmt(n)
	case Expr:
		p.expr(n)
	case TableExpr:
		p.tableExpr(n)
	case *Ident:
		p.ident(n.Name)
	case *QualifiedName:
		p.qname(n)
	case *TypeName:
		p.typeName(n)
	case *Alias:
		p.alias(n)
	case *ResultTarget:
		p.target(n)
	case *OrderItem:
		p.orderItem(n)
	case *LockingClause:
		p.locking(n)
	case *Constraint:
		p.constraint(n)
	case *ColumnDef:
		p.columnDef(n)
	case *SetClause:
		p.ident(n.Column.Name)
		p.s(" = ")
		p.expr(n.Value)
	case *When:
		p.s("WHEN ")
		p.expr(n.Cond)
		p.s(" THEN ")
		p.expr(n.Result)
	case *ExplainOption:
		p.explainOption(n)
	default:
		panic("ast.String: unknown node type")
	}
}

// ---------------------------------------------------------------------------
// Statements

func (p *printer) stmt(n Stmt) {
	switch n := n.(type) {
	case QueryStmt:
		p.query(n)
	case *CreateTableStmt:
		p.s("CREATE TABLE ")
		if n.IfNotExists {
			p.s("IF NOT EXISTS ")
		}
		p.qname(n.Table)
		p.s(" (")
		first := true
		for _, c := range n.Columns {
			if !first {
				p.s(", ")
			}
			first = false
			p.columnDef(c)
		}
		for _, c := range n.Constraints {
			if !first {
				p.s(", ")
			}
			first = false
			p.constraint(c)
		}
		p.s(")")
	case *CreateIndexStmt:
		p.s("CREATE ")
		if n.Unique {
			p.s("UNIQUE ")
		}
		p.s("INDEX ")
		if n.Concurrently {
			p.s("CONCURRENTLY ")
		}
		if n.IfNotExists {
			p.s("IF NOT EXISTS ")
		}
		if n.Name != "" {
			p.ident(n.Name)
			p.s(" ")
		}
		p.s("ON ")
		p.qname(n.Table)
		if n.Method != "" {
			p.s(" USING ")
			p.ident(n.Method)
		}
		p.s(" (")
		for i, c := range n.Columns {
			if i > 0 {
				p.s(", ")
			}
			if c.Expr != nil {
				p.s("(")
				p.expr(c.Expr)
				p.s(")")
			} else {
				p.ident(c.Column)
			}
			p.sortOptions(c.Dir, c.Nulls)
		}
		p.s(")")
	case *DropIndexStmt:
		p.s("DROP INDEX ")
		if n.Concurrently {
			p.s("CONCURRENTLY ")
		}
		if n.IfExists {
			p.s("IF EXISTS ")
		}
		for i, t := range n.Indexes {
			if i > 0 {
				p.s(", ")
			}
			p.qname(t)
		}
		switch n.Behavior {
		case DropCascade:
			p.s(" CASCADE")
		case DropRestrict:
			p.s(" RESTRICT")
		}
	case *DropTableStmt:
		p.s("DROP TABLE ")
		if n.IfExists {
			p.s("IF EXISTS ")
		}
		for i, t := range n.Tables {
			if i > 0 {
				p.s(", ")
			}
			p.qname(t)
		}
		switch n.Behavior {
		case DropCascade:
			p.s(" CASCADE")
		case DropRestrict:
			p.s(" RESTRICT")
		}
	case *InsertStmt:
		p.s("INSERT INTO ")
		p.qname(n.Table)
		if n.Alias != "" {
			p.s(" AS ")
			p.ident(n.Alias)
		}
		if len(n.Columns) > 0 {
			p.s(" (")
			p.idents(n.Columns)
			p.s(")")
		}
		if n.Source == nil {
			p.s(" DEFAULT VALUES")
		} else {
			p.s(" ")
			p.query(n.Source)
		}
		p.returning(n.Returning)
	case *UpdateStmt:
		p.s("UPDATE ")
		p.qname(n.Table)
		if n.Alias != "" {
			p.s(" AS ")
			p.ident(n.Alias)
		}
		p.s(" SET ")
		for i, c := range n.Set {
			if i > 0 {
				p.s(", ")
			}
			p.node(c)
		}
		if len(n.From) > 0 {
			p.s(" FROM ")
			p.fromList(n.From)
		}
		p.where(n.Where)
		p.returning(n.Returning)
	case *DeleteStmt:
		p.s("DELETE FROM ")
		p.qname(n.Table)
		if n.Alias != "" {
			p.s(" AS ")
			p.ident(n.Alias)
		}
		if len(n.Using) > 0 {
			p.s(" USING ")
			p.fromList(n.Using)
		}
		p.where(n.Where)
		p.returning(n.Returning)
	case *BeginStmt:
		if n.Start {
			p.s("START TRANSACTION")
		} else {
			p.s("BEGIN")
		}
		p.txnModes(n.Modes)
	case *CommitStmt:
		p.s("COMMIT")
		if n.Chain {
			p.s(" AND CHAIN")
		}
	case *RollbackStmt:
		p.s("ROLLBACK")
		if n.Chain {
			p.s(" AND CHAIN")
		}
	case *SavepointStmt:
		p.s("SAVEPOINT ")
		p.ident(n.Name)
	case *ReleaseSavepointStmt:
		p.s("RELEASE SAVEPOINT ")
		p.ident(n.Name)
	case *RollbackToSavepointStmt:
		p.s("ROLLBACK TO SAVEPOINT ")
		p.ident(n.Name)
	case *SetTransactionStmt:
		p.s("SET TRANSACTION")
		p.txnModes(n.Modes)
	case *SetStmt:
		p.s("SET ")
		if n.Local {
			p.s("LOCAL ")
		}
		p.dottedName(n.Name)
		p.s(" TO ")
		if n.Default {
			p.s("DEFAULT")
		} else {
			p.exprList(n.Values)
		}
	case *ResetStmt:
		p.s("RESET ")
		if n.Name == "all" {
			p.s("ALL")
		} else {
			p.dottedName(n.Name)
		}
	case *ShowStmt:
		p.s("SHOW ")
		if n.Name == "all" {
			p.s("ALL")
		} else {
			p.dottedName(n.Name)
		}
	case *DeallocateStmt:
		p.s("DEALLOCATE ")
		if n.All {
			p.s("ALL")
		} else {
			p.s(QuoteIdent(n.Name))
		}
	case *DiscardStmt:
		p.s("DISCARD " + strings.ToUpper(n.Target))
	case *ExplainStmt:
		p.s("EXPLAIN ")
		if len(n.Options) > 0 {
			p.s("(")
			for i, o := range n.Options {
				if i > 0 {
					p.s(", ")
				}
				p.explainOption(o)
			}
			p.s(") ")
		}
		p.stmt(n.Stmt)
	default:
		panic("ast.String: unknown statement type")
	}
}

// dottedName prints a configuration parameter name such as "a.b".
func (p *printer) dottedName(name string) {
	for i, part := range strings.Split(name, ".") {
		if i > 0 {
			p.s(".")
		}
		p.ident(part)
	}
}

func (p *printer) explainOption(o *ExplainOption) {
	if isLowerWord(o.Name) {
		p.s(strings.ToUpper(o.Name))
	} else {
		p.ident(o.Name)
	}
	if o.Value != "" {
		p.s(" ")
		if isSimpleWord(o.Value) {
			p.s(o.Value)
		} else {
			p.s(QuoteString(o.Value))
		}
	}
}

func isSimpleWord(s string) bool {
	if s == "" {
		return false
	}
	if _, err := strconv.ParseInt(s, 10, 64); err == nil {
		return true
	}
	return QuoteIdent(s) == s
}

func (p *printer) txnModes(m TransactionModes) {
	var parts []string
	switch m.Isolation {
	case ReadUncommitted:
		parts = append(parts, "ISOLATION LEVEL READ UNCOMMITTED")
	case ReadCommitted:
		parts = append(parts, "ISOLATION LEVEL READ COMMITTED")
	case RepeatableRead:
		parts = append(parts, "ISOLATION LEVEL REPEATABLE READ")
	case Serializable:
		parts = append(parts, "ISOLATION LEVEL SERIALIZABLE")
	}
	switch m.Access {
	case AccessReadOnly:
		parts = append(parts, "READ ONLY")
	case AccessReadWrite:
		parts = append(parts, "READ WRITE")
	}
	switch m.Deferrable {
	case Deferrable:
		parts = append(parts, "DEFERRABLE")
	case NotDeferrable:
		parts = append(parts, "NOT DEFERRABLE")
	}
	if len(parts) > 0 {
		p.s(" ", strings.Join(parts, ", "))
	}
}

func (p *printer) columnDef(c *ColumnDef) {
	p.ident(c.Name)
	p.s(" ")
	p.typeName(c.Type)
	for _, con := range c.Constraints {
		p.s(" ")
		p.constraint(con)
	}
}

func (p *printer) constraint(c *Constraint) {
	if c.Name != "" {
		p.s("CONSTRAINT ")
		p.ident(c.Name)
		p.s(" ")
	}
	switch c.Kind {
	case ConstraintNotNull:
		p.s("NOT NULL")
	case ConstraintNull:
		p.s("NULL")
	case ConstraintDefault:
		p.s("DEFAULT ")
		p.expr(c.Expr)
	case ConstraintCheck:
		p.s("CHECK (")
		p.expr(c.Expr)
		p.s(")")
		if c.NoInherit {
			p.s(" NO INHERIT")
		}
	case ConstraintPrimaryKey:
		p.s("PRIMARY KEY")
	case ConstraintUnique:
		p.s("UNIQUE")
	}
	if len(c.Columns) > 0 {
		p.s(" (")
		p.idents(c.Columns)
		p.s(")")
	}
}

func (p *printer) idents(ids []*Ident) {
	for i, id := range ids {
		if i > 0 {
			p.s(", ")
		}
		p.ident(id.Name)
	}
}

func (p *printer) returning(ts []*ResultTarget) {
	if len(ts) > 0 {
		p.s(" RETURNING ")
		p.targets(ts)
	}
}

func (p *printer) where(e Expr) {
	if e != nil {
		p.s(" WHERE ")
		p.expr(e)
	}
}

// ---------------------------------------------------------------------------
// Queries

func (p *printer) query(q QueryStmt) {
	switch q := q.(type) {
	case *SelectStmt:
		p.s("SELECT")
		if q.Distinct {
			p.s(" DISTINCT")
			if len(q.DistinctOn) > 0 {
				p.s(" ON (")
				p.exprList(q.DistinctOn)
				p.s(")")
			}
		}
		if len(q.Targets) > 0 {
			p.s(" ")
			p.targets(q.Targets)
		}
		if len(q.From) > 0 {
			p.s(" FROM ")
			p.fromList(q.From)
		}
		p.where(q.Where)
		if len(q.GroupBy) > 0 {
			p.s(" GROUP BY ")
			p.exprList(q.GroupBy)
		}
		if q.Having != nil {
			p.s(" HAVING ")
			p.expr(q.Having)
		}
		p.tail(&q.QueryTail)
		for _, l := range q.Locking {
			p.s(" ")
			p.locking(l)
		}
	case *ValuesStmt:
		p.s("VALUES ")
		for i, row := range q.Rows {
			if i > 0 {
				p.s(", ")
			}
			p.s("(")
			p.exprList(row)
			p.s(")")
		}
		p.tail(&q.QueryTail)
	case *SetOpStmt:
		p.setOperand(q.Left)
		switch q.Op {
		case Union:
			p.s(" UNION ")
		case Intersect:
			p.s(" INTERSECT ")
		case Except:
			p.s(" EXCEPT ")
		}
		if q.All {
			p.s("ALL ")
		}
		p.setOperand(q.Right)
		p.tail(&q.QueryTail)
	default:
		panic("ast.String: unknown query type")
	}
}

func (p *printer) setOperand(q QueryStmt) {
	paren := false
	switch q := q.(type) {
	case *SetOpStmt:
		paren = true
	case *SelectStmt:
		paren = len(q.Locking) > 0
	}
	t := q.Tail()
	if len(t.OrderBy) > 0 || t.Limit != nil || t.Offset != nil {
		paren = true
	}
	if paren {
		p.s("(")
	}
	p.query(q)
	if paren {
		p.s(")")
	}
}

func (p *printer) tail(t *QueryTail) {
	if len(t.OrderBy) > 0 {
		p.s(" ORDER BY ")
		for i, o := range t.OrderBy {
			if i > 0 {
				p.s(", ")
			}
			p.orderItem(o)
		}
	}
	if t.Limit != nil {
		p.s(" LIMIT ")
		p.expr(t.Limit)
	}
	if t.Offset != nil {
		p.s(" OFFSET ")
		p.expr(t.Offset)
	}
}

func (p *printer) orderItem(o *OrderItem) {
	p.expr(o.Expr)
	p.sortOptions(o.Dir, o.Nulls)
}

func (p *printer) sortOptions(dir SortDir, nulls NullsOrder) {
	switch dir {
	case SortAsc:
		p.s(" ASC")
	case SortDesc:
		p.s(" DESC")
	}
	switch nulls {
	case NullsFirst:
		p.s(" NULLS FIRST")
	case NullsLast:
		p.s(" NULLS LAST")
	}
}

func (p *printer) locking(l *LockingClause) {
	switch l.Strength {
	case ForUpdate:
		p.s("FOR UPDATE")
	case ForNoKeyUpdate:
		p.s("FOR NO KEY UPDATE")
	case ForShare:
		p.s("FOR SHARE")
	case ForKeyShare:
		p.s("FOR KEY SHARE")
	}
	if len(l.Tables) > 0 {
		p.s(" OF ")
		for i, t := range l.Tables {
			if i > 0 {
				p.s(", ")
			}
			p.qname(t)
		}
	}
	switch l.Wait {
	case LockWaitNowait:
		p.s(" NOWAIT")
	case LockWaitSkipLocked:
		p.s(" SKIP LOCKED")
	}
}

func (p *printer) targets(ts []*ResultTarget) {
	for i, t := range ts {
		if i > 0 {
			p.s(", ")
		}
		p.target(t)
	}
}

func (p *printer) target(t *ResultTarget) {
	p.expr(t.Expr)
	if t.Alias != "" {
		p.s(" AS ")
		p.ident(t.Alias)
	}
}

func (p *printer) fromList(l []TableExpr) {
	for i, t := range l {
		if i > 0 {
			p.s(", ")
		}
		p.tableExpr(t)
	}
}

func (p *printer) tableExpr(t TableExpr) {
	switch t := t.(type) {
	case *TableRef:
		p.qname(t.Name)
		p.alias(t.Alias)
	case *SubqueryRef:
		if t.Lateral {
			p.s("LATERAL ")
		}
		p.s("(")
		p.query(t.Query)
		p.s(")")
		p.alias(t.Alias)
	case *JoinExpr:
		p.tableExpr(t.Left)
		p.s(" ")
		if t.Natural {
			p.s("NATURAL ")
		}
		switch t.Type {
		case JoinInner:
			p.s("JOIN ")
		case JoinLeft:
			p.s("LEFT JOIN ")
		case JoinRight:
			p.s("RIGHT JOIN ")
		case JoinFull:
			p.s("FULL JOIN ")
		case JoinCross:
			p.s("CROSS JOIN ")
		}
		if _, ok := t.Right.(*JoinExpr); ok {
			p.s("(")
			p.tableExpr(t.Right)
			p.s(")")
		} else {
			p.tableExpr(t.Right)
		}
		if t.On != nil {
			p.s(" ON ")
			p.expr(t.On)
		}
		if t.Using != nil {
			p.s(" USING (")
			p.idents(t.Using)
			p.s(")")
		}
	default:
		panic("ast.String: unknown table expression type")
	}
}

func (p *printer) alias(a *Alias) {
	if a == nil {
		return
	}
	p.s(" AS ")
	p.ident(a.Name)
	if len(a.Columns) > 0 {
		p.s(" (")
		p.idents(a.Columns)
		p.s(")")
	}
}

func (p *printer) qname(q *QualifiedName) {
	if q.Catalog != "" {
		p.ident(q.Catalog)
		p.s(".")
	}
	if q.Schema != "" {
		p.ident(q.Schema)
		p.s(".")
	}
	p.ident(q.Name)
}

func (p *printer) typeName(t *TypeName) {
	if t.Schema != "" {
		p.ident(t.Schema)
		p.s(".")
	}
	name := t.Name
	var suffix string
	// PostgreSQL writes the precision of time types before the time zone
	// clause: timestamp(3) without time zone.
	if (strings.HasPrefix(name, "timestamp ") || strings.HasPrefix(name, "time ")) && len(t.Mods) > 0 {
		i := strings.IndexByte(name, ' ')
		name, suffix = name[:i], name[i:]
	}
	if t.Schema != "" || !builtinTypeName(name) {
		p.ident(name)
	} else {
		p.s(name)
	}
	if len(t.Mods) > 0 {
		p.s("(")
		for i, m := range t.Mods {
			if i > 0 {
				p.s(", ")
			}
			p.s(strconv.FormatInt(m, 10))
		}
		p.s(")")
	}
	p.s(suffix)
	for i := 0; i < t.ArrayDims; i++ {
		p.s("[]")
	}
}

// builtinTypeName reports whether name is one of the SQL-standard type
// spellings that the parser recognises as keywords (and which therefore
// must not be quoted).
func builtinTypeName(name string) bool {
	switch name {
	case "int", "integer", "smallint", "bigint", "real", "float", "double precision",
		"boolean", "dec", "decimal", "numeric", "char", "character", "character varying",
		"varchar", "nchar", "national character", "national character varying",
		"timestamp", "timestamp without time zone", "timestamp with time zone",
		"time", "time without time zone", "time with time zone", "interval",
		"bit", "bit varying":
		return true
	}
	return false
}

// ---------------------------------------------------------------------------
// Expressions

func (p *printer) exprList(l []Expr) {
	for i, e := range l {
		if i > 0 {
			p.s(", ")
		}
		p.expr(e)
	}
}

// QuoteString returns s as a SQL string literal in standard syntax
// ('...' with embedded quotes doubled; backslashes are not special).
func QuoteString(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

func (p *printer) expr(e Expr) {
	switch e := e.(type) {
	case *IntegerLit:
		p.s(strconv.FormatInt(e.Value, 10))
	case *NumericLit:
		p.s(e.Text)
	case *StringLit:
		p.s(QuoteString(e.Value))
	case *BoolLit:
		if e.Value {
			p.s("TRUE")
		} else {
			p.s("FALSE")
		}
	case *NullLit:
		p.s("NULL")
	case *ParamRef:
		p.s("$", strconv.Itoa(e.Number))
	case *DefaultExpr:
		p.s("DEFAULT")
	case *ColumnRef:
		if e.Schema != "" {
			p.ident(e.Schema)
			p.s(".")
		}
		if e.Table != "" {
			p.ident(e.Table)
			p.s(".")
		}
		p.ident(e.Column)
	case *Star:
		if e.Schema != "" {
			p.ident(e.Schema)
			p.s(".")
		}
		if e.Table != "" {
			p.ident(e.Table)
			p.s(".")
		}
		p.s("*")
	case *UnaryExpr:
		p.s("(", e.Op, " ")
		p.expr(e.Operand)
		p.s(")")
	case *BinaryExpr:
		p.s("(")
		p.expr(e.Left)
		p.s(" ", e.Op, " ")
		p.expr(e.Right)
		p.s(")")
	case *BoolExpr:
		p.s("(")
		p.expr(e.Left)
		if e.Op == And {
			p.s(" AND ")
		} else {
			p.s(" OR ")
		}
		p.expr(e.Right)
		p.s(")")
	case *NotExpr:
		p.s("(NOT ")
		p.expr(e.Operand)
		p.s(")")
	case *IsExpr:
		p.s("(")
		p.expr(e.Expr)
		p.s(" IS ")
		if e.Not {
			p.s("NOT ")
		}
		switch e.Test {
		case IsNull:
			p.s("NULL")
		case IsTrue:
			p.s("TRUE")
		case IsFalse:
			p.s("FALSE")
		case IsUnknown:
			p.s("UNKNOWN")
		}
		p.s(")")
	case *DistinctFromExpr:
		p.s("(")
		p.expr(e.Left)
		if e.Not {
			p.s(" IS NOT DISTINCT FROM ")
		} else {
			p.s(" IS DISTINCT FROM ")
		}
		p.expr(e.Right)
		p.s(")")
	case *BetweenExpr:
		p.s("(")
		p.expr(e.Expr)
		if e.Not {
			p.s(" NOT")
		}
		p.s(" BETWEEN ")
		if e.Symmetric {
			p.s("SYMMETRIC ")
		}
		p.expr(e.Low)
		p.s(" AND ")
		p.expr(e.High)
		p.s(")")
	case *InExpr:
		p.s("(")
		p.expr(e.Expr)
		if e.Not {
			p.s(" NOT")
		}
		p.s(" IN (")
		if e.Query != nil {
			p.query(e.Query)
		} else {
			p.exprList(e.List)
		}
		p.s("))")
	case *LikeExpr:
		p.s("(")
		p.expr(e.Expr)
		if e.Not {
			p.s(" NOT")
		}
		if e.CaseInsensitive {
			p.s(" ILIKE ")
		} else {
			p.s(" LIKE ")
		}
		p.expr(e.Pattern)
		if e.Escape != nil {
			p.s(" ESCAPE ")
			p.expr(e.Escape)
		}
		p.s(")")
	case *QuantifiedExpr:
		p.s("(")
		p.expr(e.Left)
		p.s(" ", e.Op, " ")
		if e.Quantifier == QuantAll {
			p.s("ALL (")
		} else {
			p.s("ANY (")
		}
		p.query(e.Query)
		p.s("))")
	case *ExistsExpr:
		p.s("EXISTS (")
		p.query(e.Query)
		p.s(")")
	case *SubqueryExpr:
		p.s("(")
		p.query(e.Query)
		p.s(")")
	case *CaseExpr:
		p.s("CASE")
		if e.Operand != nil {
			p.s(" ")
			p.expr(e.Operand)
		}
		for _, w := range e.Whens {
			p.s(" ")
			p.node(w)
		}
		if e.Else != nil {
			p.s(" ELSE ")
			p.expr(e.Else)
		}
		p.s(" END")
	case *CastExpr:
		p.cast(e)
	case *FuncCall:
		if e.Schema != "" {
			p.ident(e.Schema)
			p.s(".")
		}
		p.ident(e.Name)
		p.s("(")
		if e.Star {
			p.s("*")
		} else {
			if e.Distinct {
				p.s("DISTINCT ")
			}
			p.exprList(e.Args)
		}
		p.s(")")
	case *CoalesceExpr:
		p.s("COALESCE(")
		p.exprList(e.Args)
		p.s(")")
	case *NullIfExpr:
		p.s("NULLIF(")
		p.expr(e.Left)
		p.s(", ")
		p.expr(e.Right)
		p.s(")")
	case *MinMaxExpr:
		if e.Op == Greatest {
			p.s("GREATEST(")
		} else {
			p.s("LEAST(")
		}
		p.exprList(e.Args)
		p.s(")")
	case *SQLValueFunc:
		p.s(strings.ToUpper(e.Name))
		if e.Precision >= 0 {
			p.s("(", strconv.Itoa(e.Precision), ")")
		}
	default:
		panic("ast.String: unknown expression type")
	}
}

func (p *printer) cast(e *CastExpr) {
	switch e.Syntax {
	case CastPrefix:
		if _, ok := e.Expr.(*StringLit); ok && e.Type.ArrayDims == 0 {
			p.typeName(e.Type)
			p.s(" ")
			p.expr(e.Expr)
			return
		}
	case CastColons:
		paren := false
		switch x := e.Expr.(type) {
		case *IntegerLit:
			paren = x.Value < 0
		case *NumericLit:
			paren = strings.HasPrefix(x.Text, "-")
		}
		if paren {
			p.s("(")
		}
		p.expr(e.Expr)
		if paren {
			p.s(")")
		}
		p.s("::")
		p.typeName(e.Type)
		return
	}
	p.s("CAST(")
	p.expr(e.Expr)
	p.s(" AS ")
	p.typeName(e.Type)
	p.s(")")
}

// isLowerWord reports whether s is a lower-case identifier-like word that
// the lexer folds back to itself when printed in upper case.
func isLowerWord(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'a' && c <= 'z' || c == '_' || i > 0 && c >= '0' && c <= '9') {
			return false
		}
	}
	return s != ""
}
