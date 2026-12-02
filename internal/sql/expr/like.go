package expr

import (
	"unicode"
	"unicode/utf8"

	"github.com/s1mp0l/s1mp0l-db/internal/errs"
	"github.com/s1mp0l/s1mp0l-db/internal/types"
)

// likeTok is one pattern element: a literal rune, _ (any one character) or
// % (any sequence).
type likeTok struct {
	kind byte // 'l', '_', '%'
	r    rune
}

type likePattern struct {
	toks []likeTok
	ci   bool
}

// compileLike compiles a LIKE pattern. esc is the escape character if
// hasEsc (the default is backslash; an empty ESCAPE string disables escaping). With ci
// (ILIKE) matching is case-insensitive (simple Unicode lower-casing).
func compileLike(pat string, esc rune, hasEsc, ci bool) (*likePattern, error) {
	p := &likePattern{ci: ci}
	for i := 0; i < len(pat); {
		r, n := utf8.DecodeRuneInString(pat[i:])
		i += n
		switch {
		case hasEsc && r == esc:
			if i >= len(pat) {
				return nil, &errs.Error{Code: CodeInvalidEscapeSequence, Message: "LIKE pattern must not end with escape character"}
			}
			r, n = utf8.DecodeRuneInString(pat[i:])
			i += n
			p.add('l', r)
		case r == '%':
			// Collapse %%: one % is equivalent.
			if k := len(p.toks); k > 0 && p.toks[k-1].kind == '%' {
				continue
			}
			p.add('%', 0)
		case r == '_':
			p.add('_', 0)
		default:
			p.add('l', r)
		}
	}
	return p, nil
}

func (p *likePattern) add(kind byte, r rune) {
	if p.ci {
		r = unicode.ToLower(r)
	}
	p.toks = append(p.toks, likeTok{kind: kind, r: r})
}

// match reports whether s matches the whole pattern. It is the classic
// greedy wildcard matcher with a single backtrack point, O(len(s) *
// len(pattern)) in the worst case.
func (p *likePattern) match(s string) bool {
	toks := p.toks
	ti, si := 0, 0
	starT, starS := -1, 0
	for si < len(s) {
		r, n := utf8.DecodeRuneInString(s[si:])
		if p.ci {
			r = unicode.ToLower(r)
		}
		if ti < len(toks) {
			switch t := toks[ti]; t.kind {
			case '_':
				ti++
				si += n
				continue
			case 'l':
				if t.r == r {
					ti++
					si += n
					continue
				}
			case '%':
				starT, starS = ti, si
				ti++
				continue
			}
		}
		if starT < 0 {
			return false
		}
		// Let the last % absorb one more character and retry.
		_, n0 := utf8.DecodeRuneInString(s[starS:])
		starS += n0
		ti, si = starT+1, starS
	}
	for ti < len(toks) && toks[ti].kind == '%' {
		ti++
	}
	return ti == len(toks)
}

// likeEscape validates an ESCAPE string: it must be empty (no escape
// character) or one character.
func likeEscape(d types.Datum) (rune, bool, error) {
	s := d.Text()
	if s == "" {
		return 0, false, nil
	}
	r, n := utf8.DecodeRuneInString(s)
	if n != len(s) {
		return 0, false, &errs.Error{Code: CodeInvalidEscapeSequence, Message: "invalid escape string",
			Detail: "Escape string must be empty or one character."}
	}
	return r, true, nil
}

// precompile compiles a constant pattern once; errors are left for Eval.
func (e *LikeExpr) precompile() {
	pc, ok := e.Pattern.(*Const)
	if !ok || pc.Value.IsNull() {
		return
	}
	esc, hasEsc := '\\', true
	if e.Escape != nil {
		ec, ok := e.Escape.(*Const)
		if !ok || ec.Value.IsNull() {
			return
		}
		var err error
		if esc, hasEsc, err = likeEscape(ec.Value); err != nil {
			return
		}
	}
	if p, err := compileLike(pc.Value.Text(), esc, hasEsc, e.CaseInsensitive); err == nil {
		e.compiled = p
	}
}

// Eval returns NULL if any input is NULL.
func (e *LikeExpr) Eval(ctx *EvalContext, row []types.Datum) (types.Datum, error) {
	a, err := e.Arg.Eval(ctx, row)
	if err != nil || a.IsNull() {
		return types.NullOf(types.Bool), err
	}
	p := e.compiled
	if p == nil {
		pd, err := e.Pattern.Eval(ctx, row)
		if err != nil || pd.IsNull() {
			return types.NullOf(types.Bool), err
		}
		esc, hasEsc := '\\', true
		if e.Escape != nil {
			ed, err := e.Escape.Eval(ctx, row)
			if err != nil || ed.IsNull() {
				return types.NullOf(types.Bool), err
			}
			if esc, hasEsc, err = likeEscape(ed); err != nil {
				return types.Datum{}, err
			}
		}
		if p, err = compileLike(pd.Text(), esc, hasEsc, e.CaseInsensitive); err != nil {
			return types.Datum{}, err
		}
	}
	return types.NewBool(p.match(a.Text()) != e.Not), nil
}
