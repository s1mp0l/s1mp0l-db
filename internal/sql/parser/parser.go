// Package parser implements a hand-written lexer and recursive-descent
// parser (with Pratt-style operator precedence for expressions) that turns
// SQL text into the syntax tree defined in internal/sql/ast.
//
// The accepted syntax is a subset of PostgreSQL's, with PostgreSQL's
// lexical rules, keyword classes, operator precedence and error messages.
// See doc.go for the supported syntax.
package parser

import (
	"strings"

	"github.com/s1mp0l/s1mp0l-db/internal/sql/ast"
)

// Parse parses src, which must contain at most one statement (optionally
// terminated by ';'). It returns (nil, nil) for an empty statement.
// Errors are of type *Error.
func Parse(src string) (ast.Stmt, error) {
	stmts, err := ParseScript(src)
	if err != nil {
		return nil, err
	}
	switch len(stmts) {
	case 0:
		return nil, nil
	case 1:
		return stmts[0], nil
	}
	return nil, newError(src, stmts[1].Pos(), CodeSyntaxError,
		"cannot insert multiple commands into a prepared statement")
}

// ParseScript parses a sequence of statements separated by ';'. Empty
// statements are skipped. Errors are of type *Error.
func ParseScript(src string) (stmts []ast.Stmt, err error) {
	p, err := newParser(src)
	if err != nil {
		return nil, err
	}
	defer p.recover(&err)
	for {
		for p.acceptPunct(";") {
		}
		if p.peek().kind == tkEOF {
			return stmts, nil
		}
		stmts = append(stmts, p.parseStmt())
		if !p.acceptPunct(";") && p.peek().kind != tkEOF {
			p.syntaxError()
		}
	}
}

// ParseExpr parses a single value expression, e.g. a stored DEFAULT or
// CHECK expression produced by ast.String.
func ParseExpr(src string) (e ast.Expr, err error) {
	p, err := newParser(src)
	if err != nil {
		return nil, err
	}
	defer p.recover(&err)
	e = p.parseExpr()
	if p.peek().kind != tkEOF {
		p.syntaxError()
	}
	return e, nil
}

// ParseTypeName parses a type name such as "varchar(10)" or
// "timestamp without time zone".
func ParseTypeName(src string) (t *ast.TypeName, err error) {
	p, err := newParser(src)
	if err != nil {
		return nil, err
	}
	defer p.recover(&err)
	t = p.parseTypeName()
	if p.peek().kind != tkEOF {
		p.syntaxError()
	}
	return t, nil
}

type parser struct {
	src  string
	lex  lexer
	toks []token // all tokens lexed so far
	idx  int     // index of the current token in toks

	parenQuery map[int]bool // memo for parenIsQuery, by token index
}

func newParser(src string) (*parser, error) {
	if bad := invalidUTF8(src); bad >= 0 {
		return nil, newError(src, bad, CodeCharacterNotInRepertoire,
			"invalid byte sequence for encoding \"UTF8\": 0x%02x", src[bad])
	}
	return &parser{src: src, lex: lexer{src: src}}, nil
}

// recover converts a parse error panic into an error result.
func (p *parser) recover(err *error) {
	if r := recover(); r != nil {
		e, ok := r.(*Error)
		if !ok {
			panic(r)
		}
		*err = e
	}
}

// ---------------------------------------------------------------------------
// Token access

func (p *parser) peekN(n int) *token {
	for len(p.toks) <= p.idx+n {
		if len(p.toks) > 0 && p.toks[len(p.toks)-1].kind == tkEOF {
			p.toks = append(p.toks, p.toks[len(p.toks)-1])
			continue
		}
		t, err := p.lex.next()
		if err != nil {
			panic(err)
		}
		p.toks = append(p.toks, t)
	}
	return &p.toks[p.idx+n]
}

func (p *parser) peek() *token { return p.peekN(0) }

func (p *parser) advance() token {
	t := *p.peek()
	p.idx++
	return t
}

// isKwTok reports whether t is the (unquoted) keyword kw.
func isKwTok(t *token, kw string) bool {
	return t.kind == tkIdent && t.kw != ast.NotKeyword && t.str == kw
}

func (p *parser) isKw(kw string) bool         { return isKwTok(p.peek(), kw) }
func (p *parser) isKwN(n int, kw string) bool { return isKwTok(p.peekN(n), kw) }

func (p *parser) isAnyKw(kws ...string) bool {
	for _, kw := range kws {
		if p.isKw(kw) {
			return true
		}
	}
	return false
}

func (p *parser) acceptKw(kw string) bool {
	if p.isKw(kw) {
		p.idx++
		return true
	}
	return false
}

func (p *parser) expectKw(kw string) token {
	if !p.isKw(kw) {
		p.syntaxError()
	}
	return p.advance()
}

func (p *parser) isPunct(s string) bool {
	t := p.peek()
	return t.kind == tkPunct && t.str == s
}

func (p *parser) acceptPunct(s string) bool {
	if p.isPunct(s) {
		p.idx++
		return true
	}
	return false
}

func (p *parser) expectPunct(s string) token {
	if !p.isPunct(s) {
		p.syntaxError()
	}
	return p.advance()
}

func (p *parser) isOp(s string) bool {
	t := p.peek()
	return t.kind == tkOp && t.str == s
}

// ---------------------------------------------------------------------------
// Errors

// syntaxError reports a syntax error at the current token.
func (p *parser) syntaxError() {
	p.syntaxErrorAt(p.peek())
}

func (p *parser) syntaxErrorAt(t *token) {
	if t.kind == tkEOF {
		panic(newError(p.src, len(p.src), CodeSyntaxError, "syntax error at end of input"))
	}
	panic(newError(p.src, t.pos, CodeSyntaxError, "syntax error at or near \"%s\"", p.src[t.pos:t.end]))
}

func (p *parser) errorf(pos int, code, format string, args ...any) {
	panic(newError(p.src, pos, code, format, args...))
}

// try runs f; if f reports a (non-lexical) syntax error, the token position
// is restored and try returns false.
func (p *parser) try(f func()) (ok bool) {
	save := p.idx
	defer func() {
		if r := recover(); r != nil {
			if e, isErr := r.(*Error); isErr && !e.lexical {
				p.idx = save
				ok = false
				return
			}
			panic(r)
		}
	}()
	f()
	return true
}

// ---------------------------------------------------------------------------
// Names

// colID accepts a ColId: an identifier, a quoted identifier, or an
// unreserved or column-name keyword.
func (p *parser) colID() (string, int) {
	t := p.peek()
	if !isColID(t) {
		p.syntaxError()
	}
	p.idx++
	return t.str, t.pos
}

func isColID(t *token) bool {
	switch t.kind {
	case tkQIdent:
		return true
	case tkIdent:
		return t.kw == ast.NotKeyword || t.kw == ast.UnreservedKeyword || t.kw == ast.ColNameKeyword
	}
	return false
}

// colLabel accepts any identifier or keyword.
func (p *parser) colLabel() string {
	t := p.peek()
	if t.kind != tkIdent && t.kind != tkQIdent {
		p.syntaxError()
	}
	p.idx++
	return t.str
}

func (p *parser) ident() *ast.Ident {
	name, pos := p.colID()
	return &ast.Ident{Loc: ast.Loc{Offset: pos}, Name: name}
}

// identList parses "( name, ... )".
func (p *parser) identList() []*ast.Ident {
	p.expectPunct("(")
	var ids []*ast.Ident
	for {
		ids = append(ids, p.ident())
		if !p.acceptPunct(",") {
			break
		}
	}
	p.expectPunct(")")
	return ids
}

// qualifiedName parses [catalog.][schema.]name.
func (p *parser) qualifiedName() *ast.QualifiedName {
	first, pos := p.colID()
	parts := []string{first}
	for p.isPunct(".") {
		p.idx++
		parts = append(parts, p.colLabel())
	}
	q := &ast.QualifiedName{Loc: ast.Loc{Offset: pos}}
	switch len(parts) {
	case 1:
		q.Name = parts[0]
	case 2:
		q.Schema, q.Name = parts[0], parts[1]
	case 3:
		q.Catalog, q.Schema, q.Name = parts[0], parts[1], parts[2]
	default:
		p.errorf(pos, CodeSyntaxError, "improper qualified name (too many dotted names): %s", strings.Join(parts, "."))
	}
	return q
}

func loc(t token) ast.Loc { return ast.Loc{Offset: t.pos} }

// ---------------------------------------------------------------------------
// Statements

func (p *parser) parseStmt() ast.Stmt {
	t := p.peek()
	if t.kind == tkPunct && t.str == "(" {
		return p.parseQuery()
	}
	if t.kind != tkIdent || t.kw == ast.NotKeyword {
		p.syntaxError()
	}
	switch t.str {
	case "select", "values":
		return p.parseQuery()
	case "create":
		return p.parseCreate()
	case "drop":
		return p.parseDrop()
	case "insert":
		return p.parseInsert()
	case "update":
		return p.parseUpdate()
	case "delete":
		return p.parseDelete()
	case "begin":
		p.idx++
		if !p.acceptKw("work") {
			p.acceptKw("transaction")
		}
		return &ast.BeginStmt{Loc: loc(*t), Modes: p.parseTxnModes()}
	case "start":
		p.idx++
		p.expectKw("transaction")
		return &ast.BeginStmt{Loc: loc(*t), Start: true, Modes: p.parseTxnModes()}
	case "commit", "end":
		p.idx++
		p.optWorkTransaction()
		return &ast.CommitStmt{Loc: loc(*t), Chain: p.parseChain()}
	case "rollback", "abort":
		p.idx++
		p.optWorkTransaction()
		if t.str == "rollback" && p.acceptKw("to") {
			p.acceptKw("savepoint")
			name, _ := p.colID()
			return &ast.RollbackToSavepointStmt{Loc: loc(*t), Name: name}
		}
		return &ast.RollbackStmt{Loc: loc(*t), Chain: p.parseChain()}
	case "savepoint":
		p.idx++
		name, _ := p.colID()
		return &ast.SavepointStmt{Loc: loc(*t), Name: name}
	case "release":
		p.idx++
		p.acceptKw("savepoint")
		name, _ := p.colID()
		return &ast.ReleaseSavepointStmt{Loc: loc(*t), Name: name}
	case "set":
		return p.parseSet()
	case "reset":
		return p.parseReset()
	case "show":
		return p.parseShow()
	case "explain":
		return p.parseExplain()
	case "deallocate":
		p.idx++
		p.acceptKw("prepare")
		if p.acceptKw("all") {
			return &ast.DeallocateStmt{Loc: loc(*t), All: true}
		}
		name, _ := p.colID()
		return &ast.DeallocateStmt{Loc: loc(*t), Name: name}
	case "discard":
		p.idx++
		for _, w := range []string{"all", "plans", "sequences", "temp", "temporary"} {
			if p.acceptKw(w) {
				if w == "temporary" {
					w = "temp"
				}
				return &ast.DiscardStmt{Loc: loc(*t), Target: w}
			}
		}
	}
	p.syntaxError()
	return nil
}

func (p *parser) optWorkTransaction() {
	if !p.acceptKw("work") {
		p.acceptKw("transaction")
	}
}

// parseChain parses [AND [NO] CHAIN].
func (p *parser) parseChain() bool {
	if !p.acceptKw("and") {
		return false
	}
	no := p.acceptKw("no")
	p.expectKw("chain")
	return !no
}

// parseTxnModes parses a possibly empty list of transaction modes,
// separated by commas or whitespace.
func (p *parser) parseTxnModes() ast.TransactionModes {
	var m ast.TransactionModes
	for first := true; ; first = false {
		if !first && p.acceptPunct(",") {
			if !p.parseTxnMode(&m) {
				p.syntaxError()
			}
			continue
		}
		if !p.parseTxnMode(&m) {
			return m
		}
	}
}

func (p *parser) parseTxnMode(m *ast.TransactionModes) bool {
	switch {
	case p.acceptKw("isolation"):
		p.expectKw("level")
		switch {
		case p.acceptKw("serializable"):
			m.Isolation = ast.Serializable
		case p.acceptKw("repeatable"):
			p.expectKw("read")
			m.Isolation = ast.RepeatableRead
		case p.acceptKw("read"):
			if p.acceptKw("committed") {
				m.Isolation = ast.ReadCommitted
			} else {
				p.expectKw("uncommitted")
				m.Isolation = ast.ReadUncommitted
			}
		default:
			p.syntaxError()
		}
	case p.isKw("read"):
		p.idx++
		if p.acceptKw("only") {
			m.Access = ast.AccessReadOnly
		} else {
			p.expectKw("write")
			m.Access = ast.AccessReadWrite
		}
	case p.acceptKw("deferrable"):
		m.Deferrable = ast.Deferrable
	case p.isKw("not") && p.isKwN(1, "deferrable"):
		p.idx += 2
		m.Deferrable = ast.NotDeferrable
	default:
		return false
	}
	return true
}

// varName parses a configuration parameter name: ColId[.ColId...].
func (p *parser) varName() string {
	name, _ := p.colID()
	for p.acceptPunct(".") {
		part, _ := p.colID()
		name += "." + part
	}
	return name
}

func (p *parser) parseSet() ast.Stmt {
	start := p.expectKw("set")
	if p.acceptKw("transaction") {
		return &ast.SetTransactionStmt{Loc: loc(start), Modes: p.parseTxnModesRequired()}
	}
	s := &ast.SetStmt{Loc: loc(start)}
	if p.acceptKw("local") {
		s.Local = true
	} else {
		p.acceptKw("session")
	}
	if p.isKw("time") && p.isKwN(1, "zone") {
		p.idx += 2
		s.Name = "timezone"
		if p.acceptKw("local") || p.acceptKw("default") {
			s.Default = true
		} else {
			s.Values = []ast.Expr{p.parseSetValue()}
		}
		return s
	}
	s.Name = p.varName()
	if !p.acceptKw("to") {
		if !p.isOp("=") {
			p.syntaxError()
		}
		p.idx++
	}
	if p.acceptKw("default") {
		s.Default = true
		return s
	}
	for {
		s.Values = append(s.Values, p.parseSetValue())
		if !p.acceptPunct(",") {
			return s
		}
	}
}

func (p *parser) parseTxnModesRequired() ast.TransactionModes {
	t := p.peek()
	m := p.parseTxnModes()
	if m == (ast.TransactionModes{}) {
		p.syntaxErrorAt(t)
	}
	return m
}

// parseSetValue parses a SET value: a string, a signed number, or a word
// (including TRUE, FALSE, ON), which is represented as a string constant.
func (p *parser) parseSetValue() ast.Expr {
	t := p.peek()
	switch t.kind {
	case tkString:
		p.idx++
		return &ast.StringLit{Loc: loc(*t), Value: t.str}
	case tkInteger, tkNumeric:
		return p.parsePrimary()
	case tkOp:
		if t.str == "-" || t.str == "+" {
			n := p.peekN(1)
			if n.kind == tkInteger || n.kind == tkNumeric {
				// NumericOnly: the sign is part of the constant.
				p.idx++
				num := p.parsePrimary()
				if t.str == "-" {
					return negate(num, t.pos)
				}
				return num
			}
		}
	case tkQIdent:
		p.idx++
		return &ast.StringLit{Loc: loc(*t), Value: t.str}
	case tkIdent:
		if t.kw != ast.ReservedKeyword || t.str == "true" || t.str == "false" || t.str == "on" {
			p.idx++
			return &ast.StringLit{Loc: loc(*t), Value: t.str}
		}
	}
	p.syntaxError()
	return nil
}

func (p *parser) parseReset() ast.Stmt {
	start := p.expectKw("reset")
	switch {
	case p.acceptKw("all"):
		return &ast.ResetStmt{Loc: loc(start), Name: "all"}
	case p.isKw("time") && p.isKwN(1, "zone"):
		p.idx += 2
		return &ast.ResetStmt{Loc: loc(start), Name: "timezone"}
	}
	return &ast.ResetStmt{Loc: loc(start), Name: p.varName()}
}

func (p *parser) parseShow() ast.Stmt {
	start := p.expectKw("show")
	s := &ast.ShowStmt{Loc: loc(start)}
	switch {
	case p.acceptKw("all"):
		s.Name = "all"
	case p.isKw("time") && p.isKwN(1, "zone"):
		p.idx += 2
		s.Name = "timezone"
	case p.isKw("transaction") && p.isKwN(1, "isolation"):
		p.idx += 2
		p.expectKw("level")
		s.Name = "transaction_isolation"
	case p.isKw("session") && p.isKwN(1, "authorization"):
		p.idx += 2
		s.Name = "session_authorization"
	default:
		s.Name = p.varName()
	}
	return s
}

func (p *parser) parseExplain() ast.Stmt {
	start := p.expectKw("explain")
	e := &ast.ExplainStmt{Loc: loc(start)}
	if p.isPunct("(") && !p.parenIsQuery(0) {
		p.idx++
		for {
			t := p.peek()
			if t.kind != tkIdent && t.kind != tkQIdent {
				p.syntaxError()
			}
			p.idx++
			opt := &ast.ExplainOption{Loc: loc(*t), Name: t.str}
			if t.str == "analyse" && t.kind == tkIdent {
				opt.Name = "analyze"
			}
			v := p.peek()
			switch v.kind {
			case tkIdent, tkQIdent, tkString, tkInteger, tkNumeric:
				p.idx++
				opt.Value = v.str
				if v.kind == tkInteger || v.kind == tkNumeric {
					opt.Value = p.src[v.pos:v.end]
				}
			}
			e.Options = append(e.Options, opt)
			if !p.acceptPunct(",") {
				break
			}
		}
		p.expectPunct(")")
	} else {
		if t := p.peek(); p.acceptKw("analyze") || p.acceptKw("analyse") {
			e.Options = append(e.Options, &ast.ExplainOption{Loc: loc(*t), Name: "analyze"})
		}
		if t := p.peek(); p.acceptKw("verbose") {
			e.Options = append(e.Options, &ast.ExplainOption{Loc: loc(*t), Name: "verbose"})
		}
	}
	switch {
	case p.isAnyKw("select", "values") || p.isPunct("("):
		e.Stmt = p.parseQuery()
	case p.isKw("insert"):
		e.Stmt = p.parseInsert()
	case p.isKw("update"):
		e.Stmt = p.parseUpdate()
	case p.isKw("delete"):
		e.Stmt = p.parseDelete()
	default:
		p.syntaxError()
	}
	return e
}

// ---------------------------------------------------------------------------
// CREATE TABLE / DROP TABLE

func (p *parser) parseCreate() ast.Stmt {
	start := p.expectKw("create")
	if p.isKw("unique") || p.isKw("index") {
		return p.parseCreateIndex(start)
	}
	p.expectKw("table")
	s := &ast.CreateTableStmt{Loc: loc(start)}
	if p.isKw("if") {
		p.idx++
		p.expectKw("not")
		p.expectKw("exists")
		s.IfNotExists = true
	}
	s.Table = p.qualifiedName()
	p.expectPunct("(")
	if !p.isPunct(")") {
		for {
			if p.isAnyKw("constraint", "check", "primary", "unique") {
				s.Constraints = append(s.Constraints, p.parseTableConstraint())
			} else {
				s.Columns = append(s.Columns, p.parseColumnDef())
			}
			if !p.acceptPunct(",") {
				break
			}
		}
	}
	p.expectPunct(")")
	return s
}

func (p *parser) parseColumnDef() *ast.ColumnDef {
	name, pos := p.colID()
	c := &ast.ColumnDef{Loc: ast.Loc{Offset: pos}, Name: name, Type: p.parseTypeName()}
	for {
		t := p.peek()
		con := &ast.Constraint{Loc: loc(*t)}
		if p.acceptKw("constraint") {
			con.Name, _ = p.colID()
		} else if !p.isAnyKw("not", "null", "default", "check", "primary", "unique") {
			return c
		}
		switch {
		case p.acceptKw("not"):
			p.expectKw("null")
			con.Kind = ast.ConstraintNotNull
		case p.acceptKw("null"):
			con.Kind = ast.ConstraintNull
		case p.acceptKw("default"):
			con.Kind = ast.ConstraintDefault
			// PostgreSQL restricts DEFAULT to b_expr so that a following
			// NOT NULL is not taken as part of the expression.
			con.Expr = p.parseExprPrec(precCmp)
		case p.isKw("check"):
			p.parseCheck(con)
		case p.acceptKw("primary"):
			p.expectKw("key")
			con.Kind = ast.ConstraintPrimaryKey
		case p.acceptKw("unique"):
			con.Kind = ast.ConstraintUnique
		default:
			p.syntaxError()
		}
		c.Constraints = append(c.Constraints, con)
	}
}

func (p *parser) parseCheck(con *ast.Constraint) {
	p.expectKw("check")
	con.Kind = ast.ConstraintCheck
	p.expectPunct("(")
	con.Expr = p.parseExpr()
	p.expectPunct(")")
	if p.isKw("no") && p.isKwN(1, "inherit") {
		p.idx += 2
		con.NoInherit = true
	}
}

func (p *parser) parseTableConstraint() *ast.Constraint {
	con := &ast.Constraint{Loc: loc(*p.peek())}
	if p.acceptKw("constraint") {
		con.Name, _ = p.colID()
	}
	switch {
	case p.isKw("check"):
		p.parseCheck(con)
	case p.acceptKw("primary"):
		p.expectKw("key")
		con.Kind = ast.ConstraintPrimaryKey
		con.Columns = p.identList()
	case p.acceptKw("unique"):
		con.Kind = ast.ConstraintUnique
		con.Columns = p.identList()
	default:
		p.syntaxError()
	}
	return con
}

// parseCreateIndex parses the rest of
//
//	CREATE [UNIQUE] INDEX [CONCURRENTLY] [[IF NOT EXISTS] name] ON table
//	    [USING method] ( { column | (expr) | func(...) } [ASC | DESC]
//	    [NULLS { FIRST | LAST }] [, ...] )
func (p *parser) parseCreateIndex(start token) ast.Stmt {
	s := &ast.CreateIndexStmt{Loc: loc(start)}
	s.Unique = p.acceptKw("unique")
	p.expectKw("index")
	s.Concurrently = p.acceptKw("concurrently")
	if p.isKw("if") {
		p.idx++
		p.expectKw("not")
		p.expectKw("exists")
		s.IfNotExists = true
		s.Name, _ = p.colID()
	} else if !p.isKw("on") {
		s.Name, _ = p.colID()
	}
	p.expectKw("on")
	p.acceptKw("only")
	s.Table = p.qualifiedName()
	if p.acceptKw("using") {
		s.Method = strings.ToLower(p.colLabel())
	}
	p.expectPunct("(")
	for {
		s.Columns = append(s.Columns, p.parseIndexElem())
		if !p.acceptPunct(",") {
			break
		}
	}
	p.expectPunct(")")
	return s
}

func (p *parser) parseIndexElem() *ast.IndexElem {
	t := p.peek()
	el := &ast.IndexElem{Loc: loc(*t)}
	switch {
	case p.isPunct("("):
		p.idx++
		el.Expr = p.parseExpr()
		p.expectPunct(")")
	case isColID(t) && !(p.peekN(1).kind == tkPunct && (p.peekN(1).str == "(" || p.peekN(1).str == ".")):
		el.Column, _ = p.colID()
	default:
		el.Expr = p.parsePrimary()
	}
	switch {
	case p.acceptKw("asc"):
		el.Dir = ast.SortAsc
	case p.acceptKw("desc"):
		el.Dir = ast.SortDesc
	}
	if p.acceptKw("nulls") {
		if p.acceptKw("first") {
			el.Nulls = ast.NullsFirst
		} else {
			p.expectKw("last")
			el.Nulls = ast.NullsLast
		}
	}
	return el
}

func (p *parser) parseDrop() ast.Stmt {
	start := p.expectKw("drop")
	if p.acceptKw("index") {
		s := &ast.DropIndexStmt{Loc: loc(start)}
		s.Concurrently = p.acceptKw("concurrently")
		if p.isKw("if") {
			p.idx++
			p.expectKw("exists")
			s.IfExists = true
		}
		for {
			s.Indexes = append(s.Indexes, p.qualifiedName())
			if !p.acceptPunct(",") {
				break
			}
		}
		switch {
		case p.acceptKw("cascade"):
			s.Behavior = ast.DropCascade
		case p.acceptKw("restrict"):
			s.Behavior = ast.DropRestrict
		}
		return s
	}
	p.expectKw("table")
	s := &ast.DropTableStmt{Loc: loc(start)}
	if p.isKw("if") {
		p.idx++
		p.expectKw("exists")
		s.IfExists = true
	}
	for {
		s.Tables = append(s.Tables, p.qualifiedName())
		if !p.acceptPunct(",") {
			break
		}
	}
	switch {
	case p.acceptKw("cascade"):
		s.Behavior = ast.DropCascade
	case p.acceptKw("restrict"):
		s.Behavior = ast.DropRestrict
	}
	return s
}

// ---------------------------------------------------------------------------
// INSERT / UPDATE / DELETE

func (p *parser) parseInsert() ast.Stmt {
	start := p.expectKw("insert")
	p.expectKw("into")
	s := &ast.InsertStmt{Loc: loc(start), Table: p.qualifiedName()}
	if p.acceptKw("as") {
		s.Alias, _ = p.colID()
	}
	if p.isPunct("(") && !p.isKwN(1, "select") && !p.isKwN(1, "values") && !(p.peekN(1).kind == tkPunct && p.peekN(1).str == "(") {
		s.Columns = p.identList()
	}
	if p.isKw("default") {
		p.idx++
		p.expectKw("values")
	} else {
		s.Source = p.parseQuery()
	}
	s.Returning = p.parseReturning()
	return s
}

func (p *parser) parseReturning() []*ast.ResultTarget {
	if !p.acceptKw("returning") {
		return nil
	}
	return p.parseTargetList()
}

// relationAlias parses an optional [AS] alias after the target table of
// UPDATE/DELETE. A bare alias must not be the keyword stop (SET for UPDATE).
func (p *parser) relationAlias(stop string) string {
	if p.acceptKw("as") {
		name, _ := p.colID()
		return name
	}
	if isColID(p.peek()) && (stop == "" || !p.isKw(stop)) {
		name, _ := p.colID()
		return name
	}
	return ""
}

func (p *parser) parseUpdate() ast.Stmt {
	start := p.expectKw("update")
	s := &ast.UpdateStmt{Loc: loc(start), Table: p.qualifiedName()}
	s.Alias = p.relationAlias("set")
	p.expectKw("set")
	for {
		col := p.ident()
		if !p.isOp("=") {
			p.syntaxError()
		}
		p.idx++
		s.Set = append(s.Set, &ast.SetClause{Loc: col.Loc, Column: col, Value: p.parseExprOrDefault()})
		if !p.acceptPunct(",") {
			break
		}
	}
	if p.acceptKw("from") {
		s.From = p.parseFromList()
	}
	s.Where = p.parseWhere()
	s.Returning = p.parseReturning()
	return s
}

func (p *parser) parseDelete() ast.Stmt {
	start := p.expectKw("delete")
	p.expectKw("from")
	s := &ast.DeleteStmt{Loc: loc(start), Table: p.qualifiedName()}
	s.Alias = p.relationAlias("")
	if p.acceptKw("using") {
		s.Using = p.parseFromList()
	}
	s.Where = p.parseWhere()
	s.Returning = p.parseReturning()
	return s
}

func (p *parser) parseWhere() ast.Expr {
	if p.acceptKw("where") {
		return p.parseExpr()
	}
	return nil
}

func (p *parser) parseExprOrDefault() ast.Expr {
	if t := p.peek(); p.acceptKw("default") {
		return &ast.DefaultExpr{Loc: loc(*t)}
	}
	return p.parseExpr()
}
