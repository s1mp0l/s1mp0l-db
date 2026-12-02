package parser

import (
	"math"
	"strings"

	"github.com/s1mp0l/s1mp0l-db/internal/sql/ast"
)

// Operator precedence levels, lowest to highest, following the table in
// PostgreSQL's documentation ("Operator Precedence", section 4.1.6):
//
//	OR
//	AND
//	NOT                                (right-assoc prefix)
//	IS, ISNULL, NOTNULL
//	< > = <= >= <>                     (non-associative)
//	BETWEEN IN LIKE ILIKE SIMILAR      (non-associative)
//	all other operators, e.g. ||
//	+ -                                (binary)
//	* / %
//	^
//	+ -                                (unary, right-assoc prefix)
//	::
const (
	precOr = iota + 1
	precAnd
	precNot
	precIs
	precCmp
	precLike
	precOther
	precAdd
	precMul
	precExp
	precUnary
	precCast
)

func (p *parser) parseExpr() ast.Expr { return p.parseExprPrec(precOr) }

// infixPrec returns the precedence of the infix or postfix operator at the
// current token, or 0 if the token does not continue an expression.
func (p *parser) infixPrec() int {
	t := p.peek()
	switch t.kind {
	case tkTypecast:
		return precCast
	case tkOp:
		switch t.str {
		case "^":
			return precExp
		case "*", "/", "%":
			return precMul
		case "+", "-":
			return precAdd
		case "<", ">", "=", "<=", ">=", "<>":
			return precCmp
		}
		return precOther
	case tkIdent:
		if t.kw == ast.NotKeyword {
			return 0
		}
		switch t.str {
		case "or":
			return precOr
		case "and":
			return precAnd
		case "is", "isnull", "notnull":
			return precIs
		case "between", "in", "like", "ilike", "similar":
			return precLike
		case "not":
			n := p.peekN(1)
			for _, kw := range []string{"between", "in", "like", "ilike", "similar"} {
				if isKwTok(n, kw) {
					return precLike
				}
			}
		}
	}
	return 0
}

// parseExprPrec parses an expression containing only operators with
// precedence >= minPrec.
func (p *parser) parseExprPrec(minPrec int) ast.Expr {
	left := p.parsePrefix()
	// lastNonAssoc is the level of the previous binary operator if it was
	// non-associative: a < b < c is a syntax error, as in PostgreSQL.
	lastNonAssoc := 0
	for {
		prec := p.infixPrec()
		if prec == 0 || prec < minPrec {
			return left
		}
		if prec == lastNonAssoc {
			p.syntaxError()
		}
		var binary bool
		left, binary = p.parseInfix(left, prec)
		lastNonAssoc = 0
		if binary && (prec == precCmp || prec == precLike || prec == precIs) {
			lastNonAssoc = prec
		}
	}
}

// parseInfix parses the operator at the current token with the given left
// operand. binary reports whether the construct ended with a right operand
// expression (as opposed to a postfix form such as IS NULL or IN (...)).
func (p *parser) parseInfix(left ast.Expr, prec int) (e ast.Expr, binary bool) {
	t := p.advance()
	switch t.kind {
	case tkTypecast:
		return &ast.CastExpr{Loc: loc(t), Expr: left, Type: p.parseTypeName(), Syntax: ast.CastColons}, false
	case tkOp:
		// op ANY/SOME/ALL (subquery)
		if q, quant, ok := p.parseQuantified(); ok {
			return &ast.QuantifiedExpr{Loc: loc(t), Op: t.str, Quantifier: quant, Left: left, Query: q}, false
		}
		right := p.parseExprPrec(prec + 1)
		return &ast.BinaryExpr{Loc: loc(t), Op: t.str, Left: left, Right: right}, true
	}
	switch t.str {
	case "or":
		return &ast.BoolExpr{Loc: loc(t), Op: ast.Or, Left: left, Right: p.parseExprPrec(precOr + 1)}, true
	case "and":
		return &ast.BoolExpr{Loc: loc(t), Op: ast.And, Left: left, Right: p.parseExprPrec(precAnd + 1)}, true
	case "isnull":
		return &ast.IsExpr{Loc: loc(t), Expr: left, Test: ast.IsNull}, false
	case "notnull":
		return &ast.IsExpr{Loc: loc(t), Expr: left, Not: true, Test: ast.IsNull}, false
	case "is":
		not := p.acceptKw("not")
		is := &ast.IsExpr{Loc: loc(t), Expr: left, Not: not}
		switch {
		case p.acceptKw("null"):
			is.Test = ast.IsNull
		case p.acceptKw("true"):
			is.Test = ast.IsTrue
		case p.acceptKw("false"):
			is.Test = ast.IsFalse
		case p.acceptKw("unknown"):
			is.Test = ast.IsUnknown
		case p.acceptKw("distinct"):
			p.expectKw("from")
			right := p.parseExprPrec(precIs + 1)
			return &ast.DistinctFromExpr{Loc: loc(t), Not: not, Left: left, Right: right}, true
		default:
			p.syntaxError()
		}
		return is, false
	}
	// [NOT] BETWEEN / IN / LIKE / ILIKE
	not := false
	if t.str == "not" {
		not = true
		t = p.advance()
	}
	switch t.str {
	case "between":
		b := &ast.BetweenExpr{Loc: loc(t), Expr: left, Not: not}
		if p.acceptKw("symmetric") {
			b.Symmetric = true
		} else {
			p.acceptKw("asymmetric")
		}
		b.Low = p.parseExprPrec(precLike + 1)
		p.expectKw("and")
		b.High = p.parseExprPrec(precLike + 1)
		return b, true
	case "in":
		in := &ast.InExpr{Loc: loc(t), Expr: left, Not: not}
		if p.parenIsQuery(0) {
			p.idx++
			in.Query = p.parseQuery()
		} else {
			p.expectPunct("(")
			in.List = p.parseExprList()
		}
		p.expectPunct(")")
		return in, false
	case "like", "ilike":
		l := &ast.LikeExpr{Loc: loc(t), Expr: left, Not: not, CaseInsensitive: t.str == "ilike"}
		l.Pattern = p.parseExprPrec(precLike + 1)
		if p.acceptKw("escape") {
			l.Escape = p.parseExprPrec(precLike + 1)
		}
		return l, true
	}
	// SIMILAR TO is not supported.
	p.syntaxErrorAt(&t)
	return nil, false
}

// parseQuantified parses ANY/SOME/ALL (subquery) after a binary operator.
func (p *parser) parseQuantified() (ast.QueryStmt, ast.Quantifier, bool) {
	var quant ast.Quantifier
	switch {
	case p.isKw("any"), p.isKw("some"):
		quant = ast.QuantAny
	case p.isKw("all"):
		quant = ast.QuantAll
	default:
		return nil, 0, false
	}
	p.idx++
	p.expectPunct("(")
	if !p.isAnyKw("select", "values") && !p.isPunct("(") {
		// op ANY (array) is not supported: arrays do not exist.
		p.syntaxError()
	}
	q := p.parseQuery()
	p.expectPunct(")")
	return q, quant, true
}

// parsePrefix parses a primary expression or a prefix operator expression.
func (p *parser) parsePrefix() ast.Expr {
	t := p.peek()
	switch t.kind {
	case tkOp:
		if t.str == "*" {
			break
		}
		p.idx++
		if t.str == "-" || t.str == "+" {
			operand := p.parseExprPrec(precUnary)
			if t.str == "-" {
				if lit := negate(operand, t.pos); lit != nil {
					return lit
				}
			}
			return &ast.UnaryExpr{Loc: loc(*t), Op: t.str, Operand: operand}
		}
		// Other prefix operators bind like binary "other" operators.
		return &ast.UnaryExpr{Loc: loc(*t), Op: t.str, Operand: p.parseExprPrec(precOther + 1)}
	case tkIdent:
		if t.str == "not" && t.kw != ast.NotKeyword {
			p.idx++
			return &ast.NotExpr{Loc: loc(*t), Operand: p.parseExprPrec(precNot)}
		}
	}
	return p.parsePrimary()
}

// negate folds a unary minus into a numeric constant, as PostgreSQL's
// grammar does (so that -2147483648 is an int4 constant). It returns nil if
// e is not a numeric constant.
func negate(e ast.Expr, pos int) ast.Expr {
	switch lit := e.(type) {
	case *ast.IntegerLit:
		if lit.Value == math.MinInt64 {
			return &ast.NumericLit{Loc: ast.Loc{Offset: pos}, Text: "9223372036854775808"}
		}
		return &ast.IntegerLit{Loc: ast.Loc{Offset: pos}, Value: -lit.Value}
	case *ast.NumericLit:
		text := "-" + lit.Text
		if strings.HasPrefix(lit.Text, "-") {
			text = lit.Text[1:]
		}
		return &ast.NumericLit{Loc: ast.Loc{Offset: pos}, Text: text}
	}
	return nil
}

// parsePrimary parses a constant, parameter, column reference, function
// call, parenthesised expression or subquery, or one of the special
// keyword-introduced forms (CASE, CAST, EXISTS, ...).
func (p *parser) parsePrimary() ast.Expr {
	t := p.peek()
	switch t.kind {
	case tkInteger:
		p.idx++
		return &ast.IntegerLit{Loc: loc(*t), Value: t.ival}
	case tkNumeric:
		p.idx++
		return &ast.NumericLit{Loc: loc(*t), Text: t.str}
	case tkString:
		p.idx++
		return &ast.StringLit{Loc: loc(*t), Value: t.str}
	case tkParam:
		p.idx++
		return &ast.ParamRef{Loc: loc(*t), Number: int(t.ival)}
	case tkPunct:
		if t.str == "(" {
			if p.parenIsQuery(0) {
				p.idx++
				q := p.parseQuery()
				p.expectPunct(")")
				return &ast.SubqueryExpr{Loc: loc(*t), Query: q}
			}
			p.idx++
			e := p.parseExpr()
			p.expectPunct(")")
			return e
		}
	case tkQIdent:
		return p.parseNameExpr()
	case tkIdent:
		if t.kw == ast.NotKeyword || t.kw == ast.UnreservedKeyword {
			if t.str == "double" && p.isKwN(1, "precision") {
				if e := p.tryTypedLiteral(); e != nil {
					return e
				}
			}
			return p.parseNameExpr()
		}
		return p.parseKeywordExpr(t)
	}
	p.syntaxError()
	return nil
}

// parseKeywordExpr handles primaries starting with a keyword that is not
// unreserved.
func (p *parser) parseKeywordExpr(t *token) ast.Expr {
	switch t.str {
	case "null":
		p.idx++
		return &ast.NullLit{Loc: loc(*t)}
	case "true", "false":
		p.idx++
		return &ast.BoolLit{Loc: loc(*t), Value: t.str == "true"}
	case "case":
		return p.parseCase()
	case "cast":
		p.idx++
		p.expectPunct("(")
		e := p.parseExpr()
		p.expectKw("as")
		typ := p.parseTypeName()
		p.expectPunct(")")
		return &ast.CastExpr{Loc: loc(*t), Expr: e, Type: typ, Syntax: ast.CastFunction}
	case "current_date", "current_role", "current_user", "session_user", "user", "current_catalog":
		p.idx++
		return &ast.SQLValueFunc{Loc: loc(*t), Name: t.str, Precision: -1}
	case "current_time", "current_timestamp", "localtime", "localtimestamp":
		p.idx++
		f := &ast.SQLValueFunc{Loc: loc(*t), Name: t.str, Precision: -1}
		if p.acceptPunct("(") {
			n := p.peek()
			if n.kind != tkInteger {
				p.syntaxError()
			}
			p.idx++
			if n.ival > math.MaxInt32 {
				p.syntaxErrorAt(n)
			}
			f.Precision = int(n.ival)
			p.expectPunct(")")
		}
		return f
	case "current_schema":
		if p.peekN(1).kind == tkPunct && p.peekN(1).str == "(" {
			return p.parseNameExpr()
		}
		p.idx++
		return &ast.SQLValueFunc{Loc: loc(*t), Name: t.str, Precision: -1}
	}
	if t.kw == ast.ColNameKeyword {
		if isPunctTok(p.peekN(1), "(") {
			switch t.str {
			case "exists":
				p.idx += 2
				q := p.parseQuery()
				p.expectPunct(")")
				return &ast.ExistsExpr{Loc: loc(*t), Query: q}
			case "coalesce", "greatest", "least":
				p.idx += 2
				args := p.parseExprList()
				p.expectPunct(")")
				switch t.str {
				case "coalesce":
					return &ast.CoalesceExpr{Loc: loc(*t), Args: args}
				case "greatest":
					return &ast.MinMaxExpr{Loc: loc(*t), Op: ast.Greatest, Args: args}
				}
				return &ast.MinMaxExpr{Loc: loc(*t), Op: ast.Least, Args: args}
			case "nullif":
				p.idx += 2
				l := p.parseExpr()
				p.expectPunct(",")
				r := p.parseExpr()
				p.expectPunct(")")
				return &ast.NullIfExpr{Loc: loc(*t), Left: l, Right: r}
			}
		}
		// A type keyword introducing a typed literal: timestamp '...'.
		if e := p.tryTypedLiteral(); e != nil {
			return e
		}
		// Otherwise a column-name keyword is an ordinary column name.
		if !isPunctTok(p.peekN(1), "(") {
			return p.parseNameExpr()
		}
		p.syntaxErrorAt(p.peekN(1))
	}
	if t.kw == ast.TypeFuncNameKeyword && isPunctTok(p.peekN(1), "(") {
		return p.parseNameExpr() // e.g. left(s, 2)
	}
	p.syntaxError()
	return nil
}

func isPunctTok(t *token, s string) bool { return t.kind == tkPunct && t.str == s }

// tryTypedLiteral parses "typename 'string'" if possible, else returns nil
// without consuming input.
func (p *parser) tryTypedLiteral() ast.Expr {
	var e ast.Expr
	p.try(func() {
		start := p.peek().pos
		typ := p.parseTypeName()
		s := p.peek()
		if s.kind != tkString || typ.ArrayDims > 0 {
			p.syntaxError()
		}
		p.idx++
		e = &ast.CastExpr{Loc: ast.Loc{Offset: start}, Expr: &ast.StringLit{Loc: loc(*s), Value: s.str},
			Type: typ, Syntax: ast.CastPrefix}
	})
	return e
}

// parseNameExpr parses a column reference, t.*, function call or generic
// typed literal (name 'string') starting with an identifier.
func (p *parser) parseNameExpr() ast.Expr {
	first := p.advance()
	parts := []string{first.str}
	for p.isPunct(".") {
		p.idx++
		if p.isOp("*") {
			p.idx++
			star := &ast.Star{Loc: loc(first)}
			switch len(parts) {
			case 1:
				star.Table = parts[0]
			case 2:
				star.Schema, star.Table = parts[0], parts[1]
			default:
				p.tooManyDots(first.pos, append(parts, "*"))
			}
			return star
		}
		parts = append(parts, p.colLabel())
	}
	if p.isPunct("(") {
		if len(parts) > 2 {
			p.tooManyDots(first.pos, parts)
		}
		// A type-func-name or column-name keyword can't head a qualified
		// column reference, but a reserved keyword can't be a function.
		return p.parseFuncCall(first, parts)
	}
	if first.kind == tkIdent && first.kw == ast.TypeFuncNameKeyword {
		p.syntaxErrorAt(&first)
	}
	if s := p.peek(); s.kind == tkString && len(parts) <= 2 {
		p.idx++
		typ := &ast.TypeName{Loc: loc(first), Name: parts[len(parts)-1]}
		if len(parts) == 2 {
			typ.Schema = parts[0]
		}
		return &ast.CastExpr{Loc: loc(first), Expr: &ast.StringLit{Loc: loc(*s), Value: s.str},
			Type: typ, Syntax: ast.CastPrefix}
	}
	c := &ast.ColumnRef{Loc: loc(first)}
	switch len(parts) {
	case 1:
		c.Column = parts[0]
	case 2:
		c.Table, c.Column = parts[0], parts[1]
	case 3:
		c.Schema, c.Table, c.Column = parts[0], parts[1], parts[2]
	default:
		p.tooManyDots(first.pos, parts)
	}
	return c
}

func (p *parser) tooManyDots(pos int, parts []string) {
	p.errorf(pos, CodeSyntaxError, "improper qualified name (too many dotted names): %s", strings.Join(parts, "."))
}

func (p *parser) parseFuncCall(first token, parts []string) ast.Expr {
	f := &ast.FuncCall{Loc: loc(first), Name: parts[len(parts)-1]}
	if len(parts) == 2 {
		f.Schema = parts[0]
	}
	p.expectPunct("(")
	switch {
	case p.isOp("*"):
		p.idx++
		f.Star = true
	case p.isPunct(")"):
	default:
		if p.acceptKw("distinct") {
			f.Distinct = true
		} else {
			p.acceptKw("all")
		}
		f.Args = p.parseExprList()
	}
	p.expectPunct(")")
	// Window functions, FILTER and WITHIN GROUP are not supported.
	if p.isAnyKw("over", "filter", "within") {
		p.syntaxError()
	}
	return f
}

func (p *parser) parseCase() ast.Expr {
	start := p.expectKw("case")
	c := &ast.CaseExpr{Loc: loc(start)}
	if !p.isKw("when") {
		c.Operand = p.parseExpr()
	}
	for p.isKw("when") {
		w := p.advance()
		cond := p.parseExpr()
		p.expectKw("then")
		c.Whens = append(c.Whens, &ast.When{Loc: loc(w), Cond: cond, Result: p.parseExpr()})
	}
	if len(c.Whens) == 0 {
		p.syntaxError()
	}
	if p.acceptKw("else") {
		c.Else = p.parseExpr()
	}
	p.expectKw("end")
	return c
}

// ---------------------------------------------------------------------------
// Type names

// parseTypeName parses a type name: the SQL-standard keyword types with
// their multi-word spellings and modifiers, or a generic (possibly
// schema-qualified) type name with optional modifiers, followed by
// optional array brackets.
func (p *parser) parseTypeName() *ast.TypeName {
	t := p.peek()
	typ := &ast.TypeName{Loc: loc(*t)}
	keywordType := t.kind == tkIdent && t.kw != ast.NotKeyword
	switch {
	case keywordType && t.str == "double":
		p.idx++
		p.expectKw("precision")
		typ.Name = "double precision"
	case keywordType && (t.str == "int" || t.str == "integer" || t.str == "smallint" ||
		t.str == "bigint" || t.str == "real" || t.str == "boolean"):
		p.idx++
		typ.Name = t.str
	case keywordType && (t.str == "float" || t.str == "numeric" || t.str == "decimal" || t.str == "dec"):
		p.idx++
		typ.Name = t.str
		typ.Mods = p.parseTypeMods()
	case keywordType && (t.str == "char" || t.str == "character" || t.str == "varchar" || t.str == "nchar" || t.str == "national"):
		p.idx++
		name := t.str
		if name == "national" {
			if !p.acceptKw("char") {
				p.expectKw("character")
			}
			name = "national character"
		} else if name == "nchar" {
			name = "national character"
		}
		if name != "varchar" && p.acceptKw("varying") {
			if name == "char" {
				name = "character"
			}
			name += " varying"
		}
		typ.Name = name
		typ.Mods = p.parseTypeMods()
	case keywordType && t.str == "bit":
		p.idx++
		typ.Name = "bit"
		if p.acceptKw("varying") {
			typ.Name = "bit varying"
		}
		typ.Mods = p.parseTypeMods()
	case keywordType && (t.str == "timestamp" || t.str == "time"):
		p.idx++
		typ.Mods = p.parseTypeMods()
		typ.Name = t.str
		if p.isKw("with") || p.isKw("without") {
			w := p.advance()
			p.expectKw("time")
			p.expectKw("zone")
			typ.Name += " " + w.str + " time zone"
		}
	case keywordType && t.str == "interval":
		p.idx++
		typ.Name = "interval"
		typ.Mods = p.parseTypeMods()
	default:
		// Generic type name: type_function_name [. attr_name ...]
		if t.kind == tkIdent && t.kw != ast.NotKeyword && t.kw != ast.UnreservedKeyword && t.kw != ast.TypeFuncNameKeyword {
			p.syntaxError()
		}
		if t.kind != tkIdent && t.kind != tkQIdent {
			p.syntaxError()
		}
		p.idx++
		typ.Name = t.str
		if p.acceptPunct(".") {
			typ.Schema = typ.Name
			typ.Name = p.colLabel()
			if p.isPunct(".") {
				p.syntaxError()
			}
		}
		typ.Mods = p.parseTypeMods()
	}
	for p.isPunct("[") {
		p.idx++
		if n := p.peek(); n.kind == tkInteger {
			p.idx++
		}
		p.expectPunct("]")
		typ.ArrayDims++
	}
	return typ
}

// parseTypeMods parses an optional "(n [, n ...])" list of integer type
// modifiers.
func (p *parser) parseTypeMods() []int64 {
	if !p.isPunct("(") {
		return nil
	}
	p.idx++
	var mods []int64
	for {
		neg := false
		if p.isOp("-") {
			p.idx++
			neg = true
		} else if p.isOp("+") {
			p.idx++
		}
		t := p.peek()
		if t.kind != tkInteger {
			p.syntaxError()
		}
		p.idx++
		v := t.ival
		if neg {
			v = -v
		}
		mods = append(mods, v)
		if !p.acceptPunct(",") {
			break
		}
	}
	p.expectPunct(")")
	return mods
}
