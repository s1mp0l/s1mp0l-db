package ast

// Visitor is called by Walk for each node. If Visit returns a non-nil
// visitor w, Walk visits the children of node with w and then calls
// w.Visit(nil).
type Visitor interface {
	Visit(node Node) (w Visitor)
}

// Walk traverses the tree rooted at node in depth-first order, like
// go/ast.Walk. Children are visited in source order. Nested queries
// (subqueries, INSERT sources) are traversed too.
func Walk(v Visitor, node Node) {
	if v = v.Visit(node); v == nil {
		return
	}
	switch n := node.(type) {
	// Names and auxiliary nodes
	case *Ident, *QualifiedName, *TypeName, *ExplainOption:
	case *Alias:
		walkIdents(v, n.Columns)
	case *ResultTarget:
		Walk(v, n.Expr)
	case *OrderItem:
		Walk(v, n.Expr)
	case *LockingClause:
		for _, t := range n.Tables {
			Walk(v, t)
		}

	// Queries
	case *SelectStmt:
		walkExprs(v, n.DistinctOn)
		for _, t := range n.Targets {
			Walk(v, t)
		}
		walkFrom(v, n.From)
		walkOpt(v, n.Where)
		walkExprs(v, n.GroupBy)
		walkOpt(v, n.Having)
		walkTail(v, &n.QueryTail)
		for _, l := range n.Locking {
			Walk(v, l)
		}
	case *ValuesStmt:
		for _, row := range n.Rows {
			walkExprs(v, row)
		}
		walkTail(v, &n.QueryTail)
	case *SetOpStmt:
		Walk(v, n.Left)
		Walk(v, n.Right)
		walkTail(v, &n.QueryTail)

	// FROM items
	case *TableRef:
		Walk(v, n.Name)
		if n.Alias != nil {
			Walk(v, n.Alias)
		}
	case *SubqueryRef:
		Walk(v, n.Query)
		if n.Alias != nil {
			Walk(v, n.Alias)
		}
	case *JoinExpr:
		Walk(v, n.Left)
		Walk(v, n.Right)
		walkOpt(v, n.On)
		walkIdents(v, n.Using)

	// DDL
	case *Constraint:
		walkOpt(v, n.Expr)
		walkIdents(v, n.Columns)
	case *ColumnDef:
		Walk(v, n.Type)
		for _, c := range n.Constraints {
			Walk(v, c)
		}
	case *CreateTableStmt:
		Walk(v, n.Table)
		for _, c := range n.Columns {
			Walk(v, c)
		}
		for _, c := range n.Constraints {
			Walk(v, c)
		}
	case *DropTableStmt:
		for _, t := range n.Tables {
			Walk(v, t)
		}
	case *IndexElem:
		walkOpt(v, n.Expr)
	case *CreateIndexStmt:
		Walk(v, n.Table)
		for _, c := range n.Columns {
			Walk(v, c)
		}
	case *DropIndexStmt:
		for _, t := range n.Indexes {
			Walk(v, t)
		}

	// DML
	case *InsertStmt:
		Walk(v, n.Table)
		walkIdents(v, n.Columns)
		if n.Source != nil {
			Walk(v, n.Source)
		}
		walkTargets(v, n.Returning)
	case *SetClause:
		Walk(v, n.Column)
		Walk(v, n.Value)
	case *UpdateStmt:
		Walk(v, n.Table)
		for _, s := range n.Set {
			Walk(v, s)
		}
		walkFrom(v, n.From)
		walkOpt(v, n.Where)
		walkTargets(v, n.Returning)
	case *DeleteStmt:
		Walk(v, n.Table)
		walkFrom(v, n.Using)
		walkOpt(v, n.Where)
		walkTargets(v, n.Returning)

	// Utility statements
	case *BeginStmt, *CommitStmt, *RollbackStmt, *SavepointStmt,
		*ReleaseSavepointStmt, *RollbackToSavepointStmt, *SetTransactionStmt,
		*ResetStmt, *ShowStmt, *DeallocateStmt, *DiscardStmt:
	case *SetStmt:
		walkExprs(v, n.Values)
	case *ExplainStmt:
		for _, o := range n.Options {
			Walk(v, o)
		}
		Walk(v, n.Stmt)

	// Expressions
	case *IntegerLit, *NumericLit, *StringLit, *BoolLit, *NullLit, *ParamRef,
		*DefaultExpr, *ColumnRef, *Star, *SQLValueFunc:
	case *UnaryExpr:
		Walk(v, n.Operand)
	case *BinaryExpr:
		Walk(v, n.Left)
		Walk(v, n.Right)
	case *BoolExpr:
		Walk(v, n.Left)
		Walk(v, n.Right)
	case *NotExpr:
		Walk(v, n.Operand)
	case *IsExpr:
		Walk(v, n.Expr)
	case *DistinctFromExpr:
		Walk(v, n.Left)
		Walk(v, n.Right)
	case *BetweenExpr:
		Walk(v, n.Expr)
		Walk(v, n.Low)
		Walk(v, n.High)
	case *InExpr:
		Walk(v, n.Expr)
		walkExprs(v, n.List)
		if n.Query != nil {
			Walk(v, n.Query)
		}
	case *LikeExpr:
		Walk(v, n.Expr)
		Walk(v, n.Pattern)
		walkOpt(v, n.Escape)
	case *QuantifiedExpr:
		Walk(v, n.Left)
		Walk(v, n.Query)
	case *ExistsExpr:
		Walk(v, n.Query)
	case *SubqueryExpr:
		Walk(v, n.Query)
	case *When:
		Walk(v, n.Cond)
		Walk(v, n.Result)
	case *CaseExpr:
		walkOpt(v, n.Operand)
		for _, w := range n.Whens {
			Walk(v, w)
		}
		walkOpt(v, n.Else)
	case *CastExpr:
		Walk(v, n.Expr)
		Walk(v, n.Type)
	case *FuncCall:
		walkExprs(v, n.Args)
	case *CoalesceExpr:
		walkExprs(v, n.Args)
	case *NullIfExpr:
		Walk(v, n.Left)
		Walk(v, n.Right)
	case *MinMaxExpr:
		walkExprs(v, n.Args)
	default:
		panic("ast.Walk: unknown node type")
	}
	v.Visit(nil)
}

func walkOpt(v Visitor, e Expr) {
	if e != nil {
		Walk(v, e)
	}
}

func walkExprs(v Visitor, l []Expr) {
	for _, e := range l {
		Walk(v, e)
	}
}

func walkIdents(v Visitor, l []*Ident) {
	for _, id := range l {
		Walk(v, id)
	}
}

func walkTargets(v Visitor, l []*ResultTarget) {
	for _, t := range l {
		Walk(v, t)
	}
}

func walkFrom(v Visitor, l []TableExpr) {
	for _, t := range l {
		Walk(v, t)
	}
}

func walkTail(v Visitor, t *QueryTail) {
	for _, o := range t.OrderBy {
		Walk(v, o)
	}
	walkOpt(v, t.Limit)
	walkOpt(v, t.Offset)
}

type inspector func(Node) bool

func (f inspector) Visit(n Node) Visitor {
	if n != nil && f(n) {
		return f
	}
	return nil
}

// Inspect traverses the tree rooted at node, calling f for each node. If f
// returns false, the children of that node are skipped.
func Inspect(node Node, f func(Node) bool) {
	Walk(inspector(f), node)
}
