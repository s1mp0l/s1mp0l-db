package analyzer

import (
	"slices"

	"github.com/s1mp0l/s1mp0l-db/internal/access/table"
	"github.com/s1mp0l/s1mp0l-db/internal/catalog"
	"github.com/s1mp0l/s1mp0l-db/internal/errs"
	"github.com/s1mp0l/s1mp0l-db/internal/lock"
	"github.com/s1mp0l/s1mp0l-db/internal/sql/ast"
	"github.com/s1mp0l/s1mp0l-db/internal/sql/expr"
	"github.com/s1mp0l/s1mp0l-db/internal/sql/plan"
	"github.com/s1mp0l/s1mp0l-db/internal/types"
)

// query analyzes a SELECT, VALUES or set operation.
func (a *Analyzer) query(q ast.QueryStmt) (plan.Node, error) {
	switch q := q.(type) {
	case *ast.SelectStmt:
		return a.selectStmt(q)
	case *ast.ValuesStmt:
		return a.valuesStmt(q)
	case *ast.SetOpStmt:
		return a.setOp(q)
	}
	return nil, notSupported("unsupported query %T", q)
}

// ---------------------------------------------------------------------------
// SELECT

func (a *Analyzer) selectStmt(s *ast.SelectStmt) (plan.Node, error) {
	keepUnknown := a.keepUnknown
	a.keepUnknown = false
	if len(s.GroupBy) > 0 {
		return nil, notSupported("GROUP BY is not supported yet")
	}
	if s.Having != nil {
		return nil, notSupported("HAVING is not supported yet")
	}
	var lockMode lock.Mode = lock.AccessShare
	var lockWait table.WaitPolicy
	if len(s.Locking) > 0 {
		if err := checkLocking(s); err != nil {
			return nil, err
		}
		lockMode = lock.RowShare
		switch s.Locking[0].Wait {
		case ast.LockWaitNowait:
			lockWait = table.WaitError
		case ast.LockWaitSkipLocked:
			lockWait = table.WaitSkip
		}
	}

	// FROM
	var input plan.Node = &plan.Result{}
	sc := a.newScope()
	if len(s.From) > 0 {
		var err error
		if input, sc, err = a.fromList(s.From, lockMode); err != nil {
			return nil, err
		}
	}
	// WHERE
	var where expr.Expr
	if s.Where != nil {
		var err error
		if where, err = a.bindBool(s.Where, sc, "WHERE"); err != nil {
			return nil, err
		}
		if sn, ok := input.(*plan.Scan); ok {
			if is := chooseIndexScan(sn.Table, sn.Alias, sn.Cols, where); is != nil {
				input = is
			}
		}
		input = &plan.Filter{Input: input, Pred: where}
	}
	// FOR UPDATE
	if len(s.Locking) > 0 {
		scan := input
		if f, ok := scan.(*plan.Filter); ok {
			scan = f.Input
		}
		var td *catalog.TableDesc
		switch sn := scan.(type) {
		case *plan.Scan:
			td = sn.Table
		case *plan.IndexScan:
			td = sn.Table
		default:
			return nil, notSupported("FOR UPDATE is only supported on a single table")
		}
		input = &plan.LockRows{Input: input, Table: td, Where: where, Wait: lockWait}
	}
	// Target list
	if len(s.From) == 0 {
		for _, t := range s.Targets {
			if st, ok := t.Expr.(*ast.Star); ok && st.Table == "" {
				return nil, errs.New(errs.SyntaxError, "SELECT * with no tables specified is not valid")
			}
		}
	}
	exprs, cols, err := a.targetList(s.Targets, sc, keepUnknown)
	if err != nil {
		return nil, err
	}
	return a.finishQuery(input, sc, exprs, cols, s.Distinct, s.DistinctOn, &s.QueryTail)
}

func checkLocking(s *ast.SelectStmt) error {
	if len(s.Locking) > 1 {
		return notSupported("multiple locking clauses are not supported")
	}
	lc := s.Locking[0]
	switch lc.Strength {
	case ast.ForUpdate, ast.ForNoKeyUpdate:
	default:
		return notSupported("FOR SHARE and FOR KEY SHARE are not supported (row locks are exclusive)")
	}
	if s.Distinct {
		return notSupported("FOR UPDATE is not allowed with DISTINCT clause")
	}
	if len(s.From) != 1 {
		return notSupported("FOR UPDATE is only supported on a single table")
	}
	if _, ok := s.From[0].(*ast.TableRef); !ok {
		return notSupported("FOR UPDATE is only supported on a single table")
	}
	return nil
}

// finishQuery adds the projection, ORDER BY, DISTINCT, LIMIT/OFFSET.
// exprs/cols are the target list bound over input (scope sc; nil for set
// operations, whose ORDER BY may only name output columns).
func (a *Analyzer) finishQuery(input plan.Node, sc *scope, exprs []expr.Expr, cols []plan.Column,
	distinct bool, distinctOn []ast.Expr, tail *ast.QueryTail) (plan.Node, error) {
	nvisible := len(exprs)
	allExprs := append([]expr.Expr(nil), exprs...)
	allCols := append([]plan.Column(nil), cols...)

	// resolve finds or adds the column for an ORDER BY / DISTINCT ON item.
	resolve := func(item ast.Expr, clause string) (int, error) {
		if n, ok := constInt(item); ok {
			if n < 1 || n > int64(nvisible) {
				return 0, errs.New(codeInvalidColumnRef, "%s position %d is not in select list", clause, n)
			}
			return int(n - 1), nil
		}
		if ref, ok := item.(*ast.ColumnRef); ok && ref.Table == "" {
			found := -1
			for i := 0; i < nvisible; i++ {
				if cols[i].Name != ref.Column {
					continue
				}
				if found >= 0 && !sameExpr(exprs[found], exprs[i]) {
					return 0, errs.New(codeAmbiguousColumn, "%s \"%s\" is ambiguous", clause, ref.Column)
				}
				if found < 0 {
					found = i
				}
			}
			if found >= 0 {
				return found, nil
			}
		}
		if sc == nil {
			return 0, notSupported("invalid UNION/INTERSECT/EXCEPT ORDER BY clause")
		}
		e, err := a.bind(item, sc)
		if err != nil {
			return 0, err
		}
		e = expr.ResolveUnknown(e)
		for i, x := range allExprs {
			if sameExpr(x, e) {
				return i, nil
			}
		}
		allExprs = append(allExprs, e)
		allCols = append(allCols, plan.Column{Name: e.String(), Type: e.Type(), Typmod: e.Typmod()})
		return len(allExprs) - 1, nil
	}

	var keys []plan.SortKey
	for _, o := range tail.OrderBy {
		col, err := resolve(o.Expr, "ORDER BY")
		if err != nil {
			return nil, err
		}
		k := plan.SortKey{Col: col, Desc: o.Dir == ast.SortDesc}
		switch o.Nulls {
		case ast.NullsFirst:
			k.NullsFirst = true
		case ast.NullsLast:
			k.NullsFirst = false
		default:
			k.NullsFirst = k.Desc
		}
		keys = append(keys, k)
	}
	var onCols []int
	for _, e := range distinctOn {
		col, err := resolve(e, "DISTINCT ON")
		if err != nil {
			return nil, err
		}
		onCols = append(onCols, col)
	}
	if distinct && len(distinctOn) == 0 && len(allExprs) > nvisible {
		return nil, errs.New(codeInvalidColumnRef, "for SELECT DISTINCT, ORDER BY expressions must appear in select list")
	}
	if len(onCols) > 0 && len(keys) > 0 {
		on := map[int]bool{}
		for _, c := range onCols {
			on[c] = true
		}
		for i := 0; i < len(keys) && i < len(onCols); i++ {
			if !on[keys[i].Col] {
				return nil, errs.New(codeInvalidColumnRef, "SELECT DISTINCT ON expressions must match initial ORDER BY expressions")
			}
		}
	}

	// Set operations and VALUES (sc == nil) produce their columns
	// directly; their ORDER BY can only name those.
	var n plan.Node = input
	if sc != nil {
		n = &plan.Project{Input: input, Exprs: allExprs, Cols: allCols}
	}
	if len(keys) > 0 {
		n = &plan.Sort{Input: n, Keys: keys}
	}
	if distinct {
		n = &plan.Distinct{Input: n, OnCols: onCols}
	}
	if tail.Limit != nil || tail.Offset != nil {
		lim, err := a.limitExpr(tail.Limit, "LIMIT")
		if err != nil {
			return nil, err
		}
		off, err := a.limitExpr(tail.Offset, "OFFSET")
		if err != nil {
			return nil, err
		}
		n = &plan.Limit{Input: n, Limit: lim, Offset: off}
	}
	if len(allExprs) > nvisible {
		strip := make([]expr.Expr, nvisible)
		for i := range strip {
			strip[i] = &expr.ColumnVar{Index: i, Typ: allCols[i].Type, Mod: allCols[i].Typmod, Name: allCols[i].Name}
		}
		n = &plan.Project{Input: n, Exprs: strip, Cols: cols}
	}
	return n, nil
}

// limitExpr binds a LIMIT or OFFSET expression (no columns allowed).
func (a *Analyzer) limitExpr(e ast.Expr, clause string) (expr.Expr, error) {
	if e == nil {
		return nil, nil
	}
	x, err := expr.Bind(e, &expr.TableScope{Params: a.ParamTypes})
	if err != nil {
		if errs.CodeOf(err) == errs.UndefinedColumn {
			return nil, errs.New(codeInvalidColumnRef, "argument of %s must not contain variables", clause)
		}
		return nil, err
	}
	out, err := expr.CoerceToTarget(x, types.Int8, types.NoTypmod, expr.CoerceImplicit)
	if err != nil {
		if errs.CodeOf(err) == codeDatatypeMismatch {
			return nil, errs.New(codeDatatypeMismatch, "argument of %s must be type bigint, not type %s", clause, x.Type().Name())
		}
		return nil, err
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// Target lists

// targetList binds a SELECT or RETURNING list, expanding "*".
func (a *Analyzer) targetList(targets []*ast.ResultTarget, sc *scope, keepUnknown bool) ([]expr.Expr, []plan.Column, error) {
	var exprs []expr.Expr
	var cols []plan.Column
	for _, t := range targets {
		if st, ok := t.Expr.(*ast.Star); ok {
			found := false
			for i, c := range sc.ts.Columns {
				if st.Table != "" && (c.Table != st.Table || (st.Schema != "" && c.Schema != "" && c.Schema != st.Schema)) {
					continue
				}
				found = true
				exprs = append(exprs, &expr.ColumnVar{Index: i, Typ: c.Type, Mod: c.Typmod, Name: c.Name})
				cols = append(cols, sc.cols[i])
				cols[len(cols)-1].Name = c.Name
			}
			if !found && st.Table != "" && !hasRefname(sc, st.Table) {
				return nil, nil, errs.New(errs.UndefinedTable, "missing FROM-clause entry for table \"%s\"", st.Table)
			}
			continue
		}
		e, err := a.bind(t.Expr, sc)
		if err != nil {
			return nil, nil, err
		}
		if !keepUnknown {
			e = expr.ResolveUnknown(e)
		}
		name := t.Alias
		if name == "" {
			name, _ = figureName(t.Expr)
		}
		exprs = append(exprs, e)
		cols = append(cols, outColumn(e, name, sc))
	}
	return exprs, cols, nil
}

func hasRefname(sc *scope, name string) bool {
	for _, r := range sc.refnames {
		if r == name {
			return true
		}
	}
	return false
}

// figureName returns the output column name PostgreSQL gives to an
// unaliased target expression (FigureColname) and its strength (0 for
// "?column?", 1 for a weak name such as a type name, 2 otherwise).
func figureName(e ast.Expr) (string, int) {
	switch e := e.(type) {
	case *ast.ColumnRef:
		return e.Column, 2
	case *ast.FuncCall:
		return e.Name, 2
	case *ast.CastExpr:
		if name, s := figureName(e.Expr); s > 1 {
			return name, s
		}
		if id, _, err := catalog.ResolveType(e.Type); err == nil {
			if n := catalog.TypeName(id); n != "" {
				return n, 1
			}
		}
		return e.Type.Name, 1
	case *ast.CaseExpr:
		if e.Else != nil {
			if name, s := figureName(e.Else); s > 1 {
				return name, s
			}
		}
		return "case", 1
	case *ast.BoolLit:
		return "bool", 1
	case *ast.CoalesceExpr:
		return "coalesce", 2
	case *ast.NullIfExpr:
		return "nullif", 2
	case *ast.MinMaxExpr:
		if e.Op == ast.Greatest {
			return "greatest", 2
		}
		return "least", 2
	case *ast.SQLValueFunc:
		return e.Name, 2
	case *ast.ExistsExpr:
		return "exists", 2
	}
	return "?column?", 0
}

// ---------------------------------------------------------------------------
// FROM

// fromList analyzes the FROM items (comma joins are cross joins).
func (a *Analyzer) fromList(items []ast.TableExpr, mode lock.Mode) (plan.Node, *scope, error) {
	var node plan.Node
	sc := a.newScope()
	for _, it := range items {
		n, s, err := a.fromItem(it, mode)
		if err != nil {
			return nil, nil, err
		}
		if err := checkDupRefnames(sc, s); err != nil {
			return nil, nil, err
		}
		if node == nil {
			node = n
		} else {
			node = &plan.NestLoop{Type: plan.JoinInner, Left: node, Right: n}
		}
		sc.add(s)
	}
	return node, sc, nil
}

func checkDupRefnames(a, b *scope) error {
	for _, x := range b.refnames {
		if x == "" {
			continue
		}
		for _, y := range a.refnames {
			if x == y {
				return errs.New(codeDuplicateAlias, "table name \"%s\" specified more than once", x)
			}
		}
	}
	return nil
}

func (a *Analyzer) fromItem(it ast.TableExpr, mode lock.Mode) (plan.Node, *scope, error) {
	switch it := it.(type) {
	case *ast.TableRef:
		d, err := a.lookupTable(it.Name, mode)
		if err != nil {
			return nil, nil, err
		}
		refname, qualified := d.Name, true
		if it.Alias != nil {
			refname, qualified = it.Alias.Name, false
		}
		s := tableScope(a, d, refname, qualified)
		if it.Alias != nil {
			if err := applyColumnAliases(s, it.Alias, refname); err != nil {
				return nil, nil, err
			}
		}
		return &plan.Scan{Table: d, Alias: refname, Cols: tableColumns(d)}, s, nil
	case *ast.SubqueryRef:
		if it.Lateral {
			return nil, nil, notSupported("LATERAL is not supported")
		}
		q, err := a.query(it.Query)
		if err != nil {
			return nil, nil, err
		}
		s := a.newScope()
		refname := ""
		if it.Alias != nil {
			refname = it.Alias.Name
		}
		for _, c := range q.Columns() {
			s.ts.Columns = append(s.ts.Columns, expr.ScopeColumn{Table: refname, Name: c.Name, Type: c.Type, Typmod: c.Typmod})
			s.cols = append(s.cols, c)
		}
		s.refnames = []string{refname}
		if it.Alias != nil {
			if err := applyColumnAliases(s, it.Alias, refname); err != nil {
				return nil, nil, err
			}
		}
		return q, s, nil
	case *ast.JoinExpr:
		return a.join(it, mode)
	}
	return nil, nil, notSupported("unsupported FROM item %T", it)
}

func applyColumnAliases(s *scope, al *ast.Alias, name string) error {
	if len(al.Columns) > len(s.ts.Columns) {
		return errs.New(codeInvalidColumnRef, "table \"%s\" has %d columns available but %d columns specified",
			name, len(s.ts.Columns), len(al.Columns))
	}
	for i, c := range al.Columns {
		s.ts.Columns[i].Name = c.Name
		s.cols[i].Name = c.Name
	}
	return nil
}

func (a *Analyzer) join(j *ast.JoinExpr, mode lock.Mode) (plan.Node, *scope, error) {
	if j.Natural || len(j.Using) > 0 {
		return nil, nil, notSupported("NATURAL and USING joins are not supported")
	}
	if j.Type == ast.JoinFull {
		return nil, nil, notSupported("FULL JOIN is not supported")
	}
	ln, ls, err := a.fromItem(j.Left, mode)
	if err != nil {
		return nil, nil, err
	}
	rn, rs, err := a.fromItem(j.Right, mode)
	if err != nil {
		return nil, nil, err
	}
	if err := checkDupRefnames(ls, rs); err != nil {
		return nil, nil, err
	}
	sc := a.newScope()
	sc.add(ls)
	sc.add(rs)
	var on expr.Expr
	if j.On != nil {
		if on, err = a.bindBool(j.On, sc, "JOIN/ON"); err != nil {
			return nil, nil, err
		}
	}
	switch j.Type {
	case ast.JoinInner, ast.JoinCross:
		return &plan.NestLoop{Type: plan.JoinInner, Left: ln, Right: rn, On: on}, sc, nil
	case ast.JoinLeft:
		return &plan.NestLoop{Type: plan.JoinLeft, Left: ln, Right: rn, On: on}, sc, nil
	case ast.JoinRight:
		// Right join = left join with swapped inputs; the ON condition is
		// remapped and the columns reordered back.
		nl, nr := len(ls.ts.Columns), len(rs.ts.Columns)
		remap := func(i int) int {
			if i < nl {
				return i + nr
			}
			return i - nl
		}
		var swapped expr.Expr
		if on != nil {
			swapped = remapVars(on, remap)
		}
		loop := &plan.NestLoop{Type: plan.JoinLeft, Left: rn, Right: ln, On: swapped}
		cols := loop.Columns()
		exprs := make([]expr.Expr, nl+nr)
		outCols := make([]plan.Column, nl+nr)
		for i := range exprs {
			k := remap(i)
			exprs[i] = &expr.ColumnVar{Index: k, Typ: cols[k].Type, Mod: cols[k].Typmod, Name: cols[k].Name}
			outCols[i] = cols[k]
		}
		return &plan.Project{Input: loop, Exprs: exprs, Cols: outCols}, sc, nil
	}
	return nil, nil, notSupported("unsupported join type")
}

// remapVars returns e with ColumnVar indexes mapped by f.
func remapVars(e expr.Expr, f func(int) int) expr.Expr {
	if v, ok := e.(*expr.ColumnVar); ok {
		n := *v
		n.Index = f(v.Index)
		return &n
	}
	ch := e.Children()
	if len(ch) == 0 {
		return e
	}
	nc := make([]expr.Expr, len(ch))
	for i, c := range ch {
		nc[i] = remapVars(c, f)
	}
	return e.WithChildren(nc)
}

// ---------------------------------------------------------------------------
// VALUES and set operations

func (a *Analyzer) valuesStmt(v *ast.ValuesStmt) (plan.Node, error) {
	width := len(v.Rows[0])
	rows := make([][]expr.Expr, len(v.Rows))
	for i, r := range v.Rows {
		if len(r) != width {
			return nil, errs.New(errs.SyntaxError, "VALUES lists must all be the same length")
		}
		rows[i] = make([]expr.Expr, width)
		for j, item := range r {
			e, err := a.bind(item, nil)
			if err != nil {
				return nil, err
			}
			rows[i][j] = e
		}
	}
	cols := make([]plan.Column, width)
	for j := 0; j < width; j++ {
		col := make([]expr.Expr, len(rows))
		for i := range rows {
			col[i] = rows[i][j]
		}
		typ, mod, err := commonType(col, "VALUES")
		if err != nil {
			return nil, err
		}
		for i := range rows {
			if rows[i][j], err = expr.CoerceToTarget(rows[i][j], typ, types.NoTypmod, expr.CoerceImplicit); err != nil {
				return nil, err
			}
		}
		cols[j] = plan.Column{Name: "column" + itoa(j+1), Type: typ, Typmod: mod}
	}
	n := &plan.Values{Rows: rows, Cols: cols}
	return a.finishSetQuery(n, &v.QueryTail)
}

// finishSetQuery adds ORDER BY / LIMIT over output columns only.
func (a *Analyzer) finishSetQuery(n plan.Node, tail *ast.QueryTail) (plan.Node, error) {
	if len(tail.OrderBy) == 0 && tail.Limit == nil && tail.Offset == nil {
		return n, nil
	}
	cols := n.Columns()
	exprs := make([]expr.Expr, len(cols))
	for i, c := range cols {
		exprs[i] = &expr.ColumnVar{Index: i, Typ: c.Type, Mod: c.Typmod, Name: c.Name}
	}
	out, err := a.finishQuery(n, nil, exprs, cols, false, nil, tail)
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (a *Analyzer) setOp(s *ast.SetOpStmt) (plan.Node, error) {
	l, err := a.query(s.Left)
	if err != nil {
		return nil, err
	}
	r, err := a.query(s.Right)
	if err != nil {
		return nil, err
	}
	name := [...]string{"UNION", "INTERSECT", "EXCEPT"}[s.Op]
	lc, rc := l.Columns(), r.Columns()
	if len(lc) != len(rc) {
		return nil, errs.New(errs.SyntaxError, "each %s query must have the same number of columns", name)
	}
	cols := make([]plan.Column, len(lc))
	lex := make([]expr.Expr, len(lc))
	rex := make([]expr.Expr, len(lc))
	needL, needR := false, false
	for i := range lc {
		lv := &expr.ColumnVar{Index: i, Typ: lc[i].Type, Mod: lc[i].Typmod, Name: lc[i].Name}
		rv := &expr.ColumnVar{Index: i, Typ: rc[i].Type, Mod: rc[i].Typmod, Name: rc[i].Name}
		typ, mod, err := commonType([]expr.Expr{lv, rv}, name)
		if err != nil {
			return nil, err
		}
		if lex[i], err = expr.CoerceToTarget(lv, typ, types.NoTypmod, expr.CoerceImplicit); err != nil {
			return nil, err
		}
		if rex[i], err = expr.CoerceToTarget(rv, typ, types.NoTypmod, expr.CoerceImplicit); err != nil {
			return nil, err
		}
		needL = needL || lex[i] != expr.Expr(lv)
		needR = needR || rex[i] != expr.Expr(rv)
		cols[i] = plan.Column{Name: lc[i].Name, Type: typ, Typmod: mod}
	}
	if needL {
		l = &plan.Project{Input: l, Exprs: lex, Cols: cols}
	}
	if needR {
		r = &plan.Project{Input: r, Exprs: rex, Cols: cols}
	}
	op := [...]plan.SetOpKind{plan.Union, plan.Intersect, plan.Except}[s.Op]
	n := &plan.SetOp{Op: op, All: s.All, Left: l, Right: r, Cols: cols}
	return a.finishSetQuery(n, &s.QueryTail)
}

// commonType implements PostgreSQL's select_common_type for the
// expressions of a VALUES column or set-operation column.
func commonType(es []expr.Expr, construct string) (types.ID, int32, error) {
	ptype := types.Invalid
	pmod := types.NoTypmod
	sameMod := true
	for _, e := range es {
		t := e.Type()
		if t == types.Invalid {
			continue
		}
		if ptype == types.Invalid {
			ptype, pmod = t, e.Typmod()
			continue
		}
		if t == ptype {
			sameMod = sameMod && e.Typmod() == pmod
			continue
		}
		sameMod = false
		if category(t) != category(ptype) {
			return 0, 0, errs.New(codeDatatypeMismatch, "%s types %s and %s cannot be matched", construct, ptype.Name(), t.Name())
		}
		if !preferred(ptype) && expr.CanCoerce(ptype, t, expr.CoerceImplicit) && !expr.CanCoerce(t, ptype, expr.CoerceImplicit) {
			ptype = t
		}
	}
	if ptype == types.Invalid {
		return types.Text, types.NoTypmod, nil
	}
	for _, e := range es {
		if !expr.CanCoerce(e.Type(), ptype, expr.CoerceImplicit) {
			return 0, 0, errs.New(codeCannotCoerce, "%s could not convert type %s to %s", construct, e.Type().Name(), ptype.Name())
		}
		if e.Type() == types.Invalid {
			sameMod = false
		}
	}
	if !sameMod {
		pmod = types.NoTypmod
	}
	return ptype, pmod, nil
}

func category(t types.ID) byte {
	switch {
	case t == types.Bool:
		return 'B'
	case t.IsNumeric():
		return 'N'
	case t.IsString():
		return 'S'
	case t == types.Timestamp:
		return 'D'
	}
	return 'X'
}

func preferred(t types.ID) bool {
	switch t {
	case types.Bool, types.Float8, types.Text, types.Timestamp:
		return true
	}
	return false
}

// sameExpr reports whether two bound expressions are the same: equal
// text and the same input columns (column names alone may repeat).
func sameExpr(a, b expr.Expr) bool {
	if a.String() != b.String() || a.Type() != b.Type() || a.Typmod() != b.Typmod() {
		return false
	}
	return slices.Equal(varIndexes(a), varIndexes(b))
}

func varIndexes(e expr.Expr) []int {
	var out []int
	expr.Walk(e, func(x expr.Expr) bool {
		if v, ok := x.(*expr.ColumnVar); ok {
			out = append(out, v.Index)
		}
		return true
	})
	return out
}
