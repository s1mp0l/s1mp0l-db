package parser

import "github.com/s1mp0l/s1mp0l-db/internal/sql/ast"

// parseQuery parses a full query: set operations over SELECT/VALUES/
// parenthesised queries, followed by ORDER BY, LIMIT/OFFSET/FETCH and
// locking clauses.
func (p *parser) parseQuery() ast.QueryStmt {
	q := p.parseSetOps(1)
	p.parseQueryTail(q)
	return q
}

// Set operation precedence: INTERSECT binds tighter than UNION/EXCEPT; all
// are left-associative.
func setOpPrec(t *token) (ast.SetOp, int) {
	switch {
	case isKwTok(t, "union"):
		return ast.Union, 1
	case isKwTok(t, "except"):
		return ast.Except, 1
	case isKwTok(t, "intersect"):
		return ast.Intersect, 2
	}
	return 0, 0
}

func (p *parser) parseSetOps(minPrec int) ast.QueryStmt {
	left := p.parseQueryPrimary()
	for {
		op, prec := setOpPrec(p.peek())
		if prec == 0 || prec < minPrec {
			return left
		}
		t := p.advance()
		all := p.acceptKw("all")
		if !all {
			p.acceptKw("distinct")
		}
		right := p.parseSetOps(prec + 1)
		left = &ast.SetOpStmt{Loc: loc(t), Op: op, All: all, Left: left, Right: right}
	}
}

func (p *parser) parseQueryPrimary() ast.QueryStmt {
	switch {
	case p.isPunct("("):
		p.idx++
		q := p.parseQuery()
		p.expectPunct(")")
		return q
	case p.isKw("select"):
		return p.parseSelectClause()
	case p.isKw("values"):
		return p.parseValues()
	}
	p.syntaxError()
	return nil
}

func (p *parser) parseValues() *ast.ValuesStmt {
	start := p.expectKw("values")
	v := &ast.ValuesStmt{Loc: loc(start)}
	for {
		row := p.expectPunct("(")
		var exprs []ast.Expr
		for {
			exprs = append(exprs, p.parseExprOrDefault())
			if !p.acceptPunct(",") {
				break
			}
		}
		p.expectPunct(")")
		if len(v.Rows) > 0 && len(exprs) != len(v.Rows[0]) {
			p.errorf(row.pos, CodeSyntaxError, "VALUES lists must all be the same length")
		}
		v.Rows = append(v.Rows, exprs)
		if !p.acceptPunct(",") {
			return v
		}
	}
}

// targetListEnd reports whether the current token cannot start a target
// list (allowing an empty SELECT list, as PostgreSQL does).
func (p *parser) targetListEnd() bool {
	t := p.peek()
	switch t.kind {
	case tkEOF:
		return true
	case tkPunct:
		return t.str == ";" || t.str == ")"
	}
	return p.isAnyKw("from", "where", "group", "having", "order", "limit", "offset",
		"fetch", "union", "intersect", "except", "for", "window", "into")
}

func (p *parser) parseSelectClause() *ast.SelectStmt {
	start := p.expectKw("select")
	s := &ast.SelectStmt{Loc: loc(start)}
	if p.acceptKw("distinct") {
		s.Distinct = true
		if p.acceptKw("on") {
			p.expectPunct("(")
			s.DistinctOn = p.parseExprList()
			p.expectPunct(")")
		}
		s.Targets = p.parseTargetList()
	} else {
		p.acceptKw("all")
		if !p.targetListEnd() {
			s.Targets = p.parseTargetList()
		}
	}
	if p.acceptKw("from") {
		s.From = p.parseFromList()
	}
	s.Where = p.parseWhere()
	if p.isKw("group") {
		p.idx++
		p.expectKw("by")
		s.GroupBy = p.parseExprList()
	}
	if p.acceptKw("having") {
		s.Having = p.parseExpr()
	}
	return s
}

func (p *parser) parseExprList() []ast.Expr {
	var l []ast.Expr
	for {
		l = append(l, p.parseExpr())
		if !p.acceptPunct(",") {
			return l
		}
	}
}

// parseQueryTail parses ORDER BY, LIMIT/OFFSET/FETCH (in any order) and
// FOR UPDATE/SHARE clauses and attaches them to q.
func (p *parser) parseQueryTail(q ast.QueryStmt) {
	tail := q.Tail()
	if t := p.peek(); p.isKw("order") {
		p.idx++
		p.expectKw("by")
		if tail.OrderBy != nil {
			p.errorf(t.pos, CodeSyntaxError, "multiple ORDER BY clauses not allowed")
		}
		for {
			tail.OrderBy = append(tail.OrderBy, p.parseOrderItem())
			if !p.acceptPunct(",") {
				break
			}
		}
	}
	limitSeen, offsetSeen := false, false
	for {
		t := p.peek()
		switch {
		case p.isKw("limit"):
			p.idx++
			if limitSeen || tail.Limit != nil {
				p.errorf(t.pos, CodeSyntaxError, "multiple LIMIT clauses not allowed")
			}
			limitSeen = true
			if !p.acceptKw("all") {
				tail.Limit = p.parseExpr()
			}
			if p.isPunct(",") {
				p.errorf(t.pos, CodeSyntaxError, "LIMIT #,# syntax is not supported")
			}
		case p.isKw("fetch"):
			p.idx++
			if limitSeen || tail.Limit != nil {
				p.errorf(t.pos, CodeSyntaxError, "multiple LIMIT clauses not allowed")
			}
			limitSeen = true
			if !p.acceptKw("first") {
				p.expectKw("next")
			}
			if p.isKw("row") || p.isKw("rows") {
				tail.Limit = &ast.IntegerLit{Loc: loc(*p.peek()), Value: 1}
			} else {
				tail.Limit = p.parseExprPrec(precUnary)
			}
			if !p.acceptKw("row") {
				p.expectKw("rows")
			}
			p.expectKw("only")
		case p.isKw("offset"):
			p.idx++
			if offsetSeen || tail.Offset != nil {
				p.errorf(t.pos, CodeSyntaxError, "multiple OFFSET clauses not allowed")
			}
			offsetSeen = true
			tail.Offset = p.parseExpr()
			if !p.acceptKw("row") {
				p.acceptKw("rows")
			}
		default:
			p.parseLocking(q)
			return
		}
	}
}

func (p *parser) parseLocking(q ast.QueryStmt) {
	for p.isKw("for") {
		t := p.advance()
		l := &ast.LockingClause{Loc: loc(t)}
		switch {
		case p.acceptKw("update"):
			l.Strength = ast.ForUpdate
		case p.acceptKw("share"):
			l.Strength = ast.ForShare
		case p.acceptKw("no"):
			p.expectKw("key")
			p.expectKw("update")
			l.Strength = ast.ForNoKeyUpdate
		case p.acceptKw("key"):
			p.expectKw("share")
			l.Strength = ast.ForKeyShare
		default:
			p.syntaxError()
		}
		if p.acceptKw("of") {
			for {
				l.Tables = append(l.Tables, p.qualifiedName())
				if !p.acceptPunct(",") {
					break
				}
			}
		}
		switch {
		case p.acceptKw("nowait"):
			l.Wait = ast.LockWaitNowait
		case p.acceptKw("skip"):
			p.expectKw("locked")
			l.Wait = ast.LockWaitSkipLocked
		}
		sel, ok := q.(*ast.SelectStmt)
		if !ok {
			what := "VALUES"
			if _, isSetOp := q.(*ast.SetOpStmt); isSetOp {
				what = "UNION/INTERSECT/EXCEPT"
			}
			p.errorf(t.pos, CodeFeatureNotSupported, "FOR %s is not allowed with %s", lockName(l.Strength), what)
		}
		sel.Locking = append(sel.Locking, l)
	}
}

func lockName(s ast.LockStrength) string {
	switch s {
	case ast.ForNoKeyUpdate:
		return "NO KEY UPDATE"
	case ast.ForShare:
		return "SHARE"
	case ast.ForKeyShare:
		return "KEY SHARE"
	}
	return "UPDATE"
}

func (p *parser) parseOrderItem() *ast.OrderItem {
	t := p.peek()
	o := &ast.OrderItem{Loc: loc(*t), Expr: p.parseExpr()}
	switch {
	case p.acceptKw("asc"):
		o.Dir = ast.SortAsc
	case p.acceptKw("desc"):
		o.Dir = ast.SortDesc
	}
	if p.acceptKw("nulls") {
		if p.acceptKw("first") {
			o.Nulls = ast.NullsFirst
		} else {
			p.expectKw("last")
			o.Nulls = ast.NullsLast
		}
	}
	return o
}

// parseTargetList parses a SELECT or RETURNING list.
func (p *parser) parseTargetList() []*ast.ResultTarget {
	var l []*ast.ResultTarget
	for {
		t := p.peek()
		rt := &ast.ResultTarget{Loc: loc(*t)}
		if t.kind == tkOp && t.str == "*" {
			p.idx++
			rt.Expr = &ast.Star{Loc: loc(*t)}
		} else {
			rt.Expr = p.parseExpr()
			if p.acceptKw("as") {
				rt.Alias = p.colLabel()
			} else if a := p.peek(); a.kind == tkQIdent || a.kind == tkIdent &&
				(a.kw == ast.NotKeyword || a.kw == ast.UnreservedKeyword) {
				// Bare column label. PostgreSQL allows most keywords here;
				// we allow non-keywords and unreserved keywords.
				p.idx++
				rt.Alias = a.str
			}
		}
		l = append(l, rt)
		if !p.acceptPunct(",") {
			return l
		}
	}
}

// ---------------------------------------------------------------------------
// FROM clause

func (p *parser) parseFromList() []ast.TableExpr {
	var l []ast.TableExpr
	for {
		l = append(l, p.parseJoins(p.parseTablePrimary()))
		if !p.acceptPunct(",") {
			return l
		}
	}
}

func (p *parser) atJoin() bool {
	return p.isAnyKw("join", "inner", "left", "right", "full", "cross", "natural")
}

// parseJoins parses a chain of joins onto left. Joins are left-associative;
// as in PostgreSQL's grammar, a qualified join whose right side is itself
// followed by a join (a JOIN b JOIN c ON x ON y) nests to the right.
func (p *parser) parseJoins(left ast.TableExpr) ast.TableExpr {
	for p.atJoin() {
		t := p.peek()
		j := &ast.JoinExpr{Loc: loc(*t), Left: left}
		switch {
		case p.acceptKw("cross"):
			j.Type = ast.JoinCross
		default:
			j.Natural = p.acceptKw("natural")
			switch {
			case p.acceptKw("inner"):
				j.Type = ast.JoinInner
			case p.acceptKw("left"):
				j.Type = ast.JoinLeft
				p.acceptKw("outer")
			case p.acceptKw("right"):
				j.Type = ast.JoinRight
				p.acceptKw("outer")
			case p.acceptKw("full"):
				j.Type = ast.JoinFull
				p.acceptKw("outer")
			}
		}
		p.expectKw("join")
		j.Right = p.parseTablePrimary()
		if j.Type != ast.JoinCross && !j.Natural {
			if p.atJoin() {
				j.Right = p.parseJoins(j.Right)
			}
			switch {
			case p.acceptKw("on"):
				j.On = p.parseExpr()
			case p.acceptKw("using"):
				j.Using = p.identList()
			default:
				p.syntaxError()
			}
		}
		left = j
	}
	return left
}

func (p *parser) parseTablePrimary() ast.TableExpr {
	t := p.peek()
	lateral := p.acceptKw("lateral")
	if p.isPunct("(") {
		if lateral || p.parenIsQuery(0) {
			p.idx++
			q := p.parseQuery()
			p.expectPunct(")")
			return &ast.SubqueryRef{Loc: loc(*t), Lateral: lateral, Query: q, Alias: p.parseAlias()}
		}
		p.idx++
		j := p.parseJoins(p.parseTablePrimary())
		p.expectPunct(")")
		return j
	}
	name := p.qualifiedName()
	return &ast.TableRef{Loc: name.Loc, Name: name, Alias: p.parseAlias()}
}

// parseAlias parses an optional [AS] alias [(columns)].
func (p *parser) parseAlias() *ast.Alias {
	t := p.peek()
	if !p.acceptKw("as") && !isColID(t) {
		return nil
	}
	name, _ := p.colID()
	a := &ast.Alias{Loc: loc(*t), Name: name}
	if p.isPunct("(") {
		a.Columns = p.identList()
	}
	return a
}

// parenIsQuery reports whether the "(" at lookahead offset n opens a
// parenthesised query (PostgreSQL's select_with_parens) rather than a
// parenthesised expression or join. That is the case if it is directly
// followed by SELECT or VALUES, or if it is followed by a parenthesised
// query that is in turn followed by ")" or by a token that can only
// continue a query (UNION, ORDER BY, LIMIT, ...).
func (p *parser) parenIsQuery(n int) bool {
	abs := p.idx + n
	if v, ok := p.parenQuery[abs]; ok {
		return v
	}
	res := false
	switch next := p.peekN(n + 1); {
	case isKwTok(next, "select"), isKwTok(next, "values"):
		res = true
	case isPunctTok(next, "(") && p.parenIsQuery(n+1):
		after := p.peekN(p.matchParen(n+1) + 1)
		res = isPunctTok(after, ")")
		for _, kw := range []string{"union", "intersect", "except", "order", "limit", "offset", "fetch", "for"} {
			res = res || isKwTok(after, kw)
		}
	}
	if p.parenQuery == nil {
		p.parenQuery = map[int]bool{}
	}
	p.parenQuery[abs] = res
	return res
}

// matchParen returns the lookahead offset of the ")" matching the "(" at
// offset n, or of the EOF token if there is none.
func (p *parser) matchParen(n int) int {
	depth := 0
	for {
		t := p.peekN(n)
		switch {
		case t.kind == tkEOF:
			return n
		case isPunctTok(t, "("):
			depth++
		case isPunctTok(t, ")"):
			depth--
			if depth == 0 {
				return n
			}
		}
		n++
	}
}
