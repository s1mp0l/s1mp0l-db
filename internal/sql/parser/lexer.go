package parser

import (
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/s1mp0l/s1mp0l-db/internal/sql/ast"
)

// maxIdentLen is NAMEDATALEN-1: longer identifiers are truncated, as in
// PostgreSQL.
const maxIdentLen = 63

type tokKind int

const (
	tkEOF       tokKind = iota
	tkIdent             // unquoted identifier or keyword; str is folded to lower case
	tkQIdent            // "quoted identifier"; str is the name
	tkString            // string constant; str is the processed value
	tkInteger           // integer constant fitting int64; ival
	tkNumeric           // other numeric constant; str is the source text
	tkParam             // $n; ival
	tkOp                // operator; str is the operator (!= normalised to <>)
	tkTypecast          // ::
	tkPunct             // ( ) , ; . [ ] :  ; str is the character
	tkBitString         // B'..' / X'..' (not supported; always a syntax error)
	tkOther             // any other character (always a syntax error)
)

type token struct {
	kind tokKind
	pos  int // byte offset of the first character
	end  int // byte offset after the last character
	str  string
	ival int64
	kw   ast.KeywordCategory // tkIdent only
}

type lexer struct {
	src string
	pos int
}

func (l *lexer) errorf(pos int, format string, args ...any) *Error {
	e := newError(l.src, pos, CodeSyntaxError, format, args...)
	e.lexical = true
	return e
}

// nearErr builds "<msg> at or near "<text>"".
func (l *lexer) nearErr(pos, end int, msg string) *Error {
	return l.errorf(pos, "%s at or near \"%s\"", msg, l.src[pos:end])
}

func isSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v'
}

func isIdentStart(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '_' || c >= 0x80
}

func isIdentCont(c byte) bool {
	return isIdentStart(c) || isDigit(c) || c == '$'
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func isOpChar(c byte) bool { return strings.IndexByte("~!@#^&|`?+-*/%<>=", c) >= 0 }

// skipSpace skips whitespace, -- comments and nested /* */ comments.
func (l *lexer) skipSpace() *Error {
	for l.pos < len(l.src) {
		c := l.src[l.pos]
		switch {
		case isSpace(c):
			l.pos++
		case c == '-' && strings.HasPrefix(l.src[l.pos:], "--"):
			for l.pos < len(l.src) && l.src[l.pos] != '\n' && l.src[l.pos] != '\r' {
				l.pos++
			}
		case c == '/' && strings.HasPrefix(l.src[l.pos:], "/*"):
			start := l.pos
			depth := 0
			for {
				if l.pos >= len(l.src) {
					return l.nearErr(start, len(l.src), "unterminated /* comment")
				}
				if strings.HasPrefix(l.src[l.pos:], "/*") {
					depth++
					l.pos += 2
				} else if strings.HasPrefix(l.src[l.pos:], "*/") {
					depth--
					l.pos += 2
					if depth == 0 {
						break
					}
				} else {
					l.pos++
				}
			}
		default:
			return nil
		}
	}
	return nil
}

// next returns the next token.
func (l *lexer) next() (token, *Error) {
	if err := l.skipSpace(); err != nil {
		return token{}, err
	}
	start := l.pos
	if start >= len(l.src) {
		return token{kind: tkEOF, pos: start, end: start}, nil
	}
	src := l.src
	c := src[start]
	var next byte
	if start+1 < len(src) {
		next = src[start+1]
	}
	switch {
	case c == '\'':
		return l.lexString(start, start, false)
	case (c == 'e' || c == 'E') && next == '\'':
		return l.lexString(start, start+1, true)
	case (c == 'b' || c == 'B' || c == 'x' || c == 'X') && next == '\'':
		return l.lexBitString(start)
	case c == '"':
		return l.lexQuotedIdent(start)
	case isIdentStart(c):
		return l.lexIdent(start), nil
	case isDigit(c) || c == '.' && isDigit(next):
		return l.lexNumber(start)
	case c == '$':
		if isDigit(next) {
			return l.lexParam(start)
		}
		if t, ok, err := l.lexDollarString(start); ok || err != nil {
			return t, err
		}
		l.pos++
		return token{kind: tkOther, pos: start, end: l.pos, str: "$"}, nil
	case c == ':' && next == ':':
		l.pos += 2
		return token{kind: tkTypecast, pos: start, end: l.pos, str: "::"}, nil
	case strings.IndexByte("(),;.[]:", c) >= 0:
		l.pos++
		return token{kind: tkPunct, pos: start, end: l.pos, str: string(c)}, nil
	case isOpChar(c):
		return l.lexOperator(start), nil
	}
	_, size := utf8.DecodeRuneInString(src[start:])
	l.pos += size
	return token{kind: tkOther, pos: start, end: l.pos, str: src[start:l.pos]}, nil
}

func (l *lexer) lexIdent(start int) token {
	for l.pos < len(l.src) && isIdentCont(l.src[l.pos]) {
		l.pos++
	}
	raw := l.src[start:l.pos]
	b := []byte(raw)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	name := string(b)
	kw := ast.LookupKeyword(name)
	if kw == ast.NotKeyword {
		name = truncateIdent(name)
	}
	return token{kind: tkIdent, pos: start, end: l.pos, str: name, kw: kw}
}

// truncateIdent truncates an identifier to maxIdentLen bytes without
// splitting a UTF-8 sequence, as PostgreSQL does (it emits a NOTICE).
func truncateIdent(s string) string {
	if len(s) <= maxIdentLen {
		return s
	}
	n := maxIdentLen
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

func (l *lexer) lexQuotedIdent(start int) (token, *Error) {
	var sb strings.Builder
	i := start + 1
	for {
		if i >= len(l.src) {
			return token{}, l.nearErr(start, len(l.src), "unterminated quoted identifier")
		}
		c := l.src[i]
		if c == '"' {
			if i+1 < len(l.src) && l.src[i+1] == '"' {
				sb.WriteByte('"')
				i += 2
				continue
			}
			i++
			break
		}
		sb.WriteByte(c)
		i++
	}
	l.pos = i
	if sb.Len() == 0 {
		return token{}, l.nearErr(start, i, "zero-length delimited identifier")
	}
	return token{kind: tkQIdent, pos: start, end: i, str: truncateIdent(sb.String())}, nil
}

// lexString lexes a quoted string starting at quote (the position of the
// opening quote; start is the token start, which differs for E'...').
// Adjacent string constants separated by whitespace containing a newline
// are concatenated, as required by the SQL standard.
func (l *lexer) lexString(start, quote int, escape bool) (token, *Error) {
	var sb strings.Builder
	i := quote + 1
	for {
		// Scan one quoted segment.
		for {
			if i >= len(l.src) {
				return token{}, l.nearErr(start, len(l.src), "unterminated quoted string")
			}
			c := l.src[i]
			if c == '\'' {
				if i+1 < len(l.src) && l.src[i+1] == '\'' {
					sb.WriteByte('\'')
					i += 2
					continue
				}
				i++
				break
			}
			if escape && c == '\\' {
				n, err := l.unescape(&sb, i, start)
				if err != nil {
					return token{}, err
				}
				i = n
				continue
			}
			sb.WriteByte(c)
			i++
		}
		// Continuation: whitespace including a newline, then another quote.
		j, ok := l.continuation(i)
		if !ok {
			break
		}
		i = j + 1
	}
	l.pos = i
	val := sb.String()
	if escape {
		if bad := invalidUTF8(val); bad >= 0 {
			e := newError(l.src, start, CodeCharacterNotInRepertoire,
				"invalid byte sequence for encoding \"UTF8\": 0x%02x", val[bad])
			e.lexical = true
			return token{}, e
		}
	}
	return token{kind: tkString, pos: start, end: i, str: val}, nil
}

// continuation reports whether the text at i is whitespace containing at
// least one newline (possibly with -- comments)
// followed by a single quote, returning the quote's position.
func (l *lexer) continuation(i int) (int, bool) {
	src := l.src
	newline := false
	for i < len(src) {
		c := src[i]
		switch {
		case c == '\n' || c == '\r':
			newline = true
			i++
		case c == ' ' || c == '\t' || c == '\f' || c == '\v':
			i++
		case strings.HasPrefix(src[i:], "--"):
			for i < len(src) && src[i] != '\n' && src[i] != '\r' {
				i++
			}
		case c == '\'' && newline:
			return i, true
		default:
			return 0, false
		}
	}
	return 0, false
}

// invalidUTF8 returns the index of the first byte of s that is not part of
// a valid UTF-8 sequence, or of a NUL byte, or -1.
func invalidUTF8(s string) int {
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 || r == 0 {
			return i
		}
		i += size
	}
	return -1
}

// unescape processes the backslash escape at src[i] in an E” string,
// appends the result to sb and returns the index after the escape.
func (l *lexer) unescape(sb *strings.Builder, i, start int) (int, *Error) {
	src := l.src
	if i+1 >= len(src) {
		return 0, l.nearErr(start, len(src), "unterminated quoted string")
	}
	c := src[i+1]
	i += 2
	switch c {
	case 'b':
		sb.WriteByte('\b')
	case 'f':
		sb.WriteByte('\f')
	case 'n':
		sb.WriteByte('\n')
	case 'r':
		sb.WriteByte('\r')
	case 't':
		sb.WriteByte('\t')
	case '0', '1', '2', '3', '4', '5', '6', '7':
		v := int(c - '0')
		for n := 1; n < 3 && i < len(src) && src[i] >= '0' && src[i] <= '7'; n++ {
			v = v*8 + int(src[i]-'0')
			i++
		}
		sb.WriteByte(byte(v))
	case 'x':
		v, n := 0, 0
		for n < 2 && i < len(src) && isHex(src[i]) {
			v = v*16 + hexVal(src[i])
			i++
			n++
		}
		if n == 0 {
			sb.WriteByte('x')
		} else {
			sb.WriteByte(byte(v))
		}
	case 'u', 'U':
		width := 4
		if c == 'U' {
			width = 8
		}
		r, ok := readHex(src, i, width)
		if !ok {
			return 0, l.escErr(i-2, "invalid Unicode escape")
		}
		i += width
		if r >= 0xD800 && r <= 0xDBFF { // high surrogate: expect \uXXXX low surrogate
			if i+1 < len(src) && src[i] == '\\' && (src[i+1] == 'u' || src[i+1] == 'U') {
				w := 4
				if src[i+1] == 'U' {
					w = 8
				}
				lo, ok := readHex(src, i+2, w)
				if ok && lo >= 0xDC00 && lo <= 0xDFFF {
					r = 0x10000 + (r-0xD800)<<10 + (lo - 0xDC00)
					i += 2 + w
				} else {
					return 0, l.escErr(i, "invalid Unicode surrogate pair")
				}
			} else {
				return 0, l.escErr(i, "invalid Unicode surrogate pair")
			}
		} else if r >= 0xDC00 && r <= 0xDFFF {
			return 0, l.escErr(i-width-2, "invalid Unicode surrogate pair")
		}
		if r == 0 || r > utf8.MaxRune {
			return 0, l.escErr(i-width-2, "invalid Unicode escape value")
		}
		sb.WriteRune(rune(r))
	default:
		// Any other character (including ' and \) stands for itself.
		_, size := utf8.DecodeRuneInString(src[i-1:])
		sb.WriteString(src[i-1 : i-1+size])
		i += size - 1
	}
	return i, nil
}

func (l *lexer) escErr(pos int, msg string) *Error {
	e := newError(l.src, pos, CodeInvalidEscapeSequence, "%s", msg)
	e.lexical = true
	return e
}

func isHex(c byte) bool {
	return isDigit(c) || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

func hexVal(c byte) int {
	switch {
	case isDigit(c):
		return int(c - '0')
	case c >= 'a' && c <= 'f':
		return int(c-'a') + 10
	}
	return int(c-'A') + 10
}

func readHex(s string, i, n int) (int, bool) {
	if i+n > len(s) {
		return 0, false
	}
	v := 0
	for k := 0; k < n; k++ {
		if !isHex(s[i+k]) {
			return 0, false
		}
		v = v*16 + hexVal(s[i+k])
	}
	return v, true
}

func (l *lexer) lexBitString(start int) (token, *Error) {
	i := start + 2
	for i < len(l.src) && l.src[i] != '\'' {
		i++
	}
	if i >= len(l.src) {
		if l.src[start] == 'b' || l.src[start] == 'B' {
			return token{}, l.nearErr(start, len(l.src), "unterminated bit string literal")
		}
		return token{}, l.nearErr(start, len(l.src), "unterminated hexadecimal string literal")
	}
	l.pos = i + 1
	return token{kind: tkBitString, pos: start, end: l.pos, str: l.src[start:l.pos]}, nil
}

// lexDollarString lexes $tag$...$tag$. ok is false if the text at start is
// not a dollar-quote delimiter.
func (l *lexer) lexDollarString(start int) (token, bool, *Error) {
	src := l.src
	i := start + 1
	if i < len(src) && src[i] != '$' {
		if !isIdentStart(src[i]) {
			return token{}, false, nil
		}
		for i < len(src) && isIdentCont(src[i]) && src[i] != '$' {
			i++
		}
	}
	if i >= len(src) || src[i] != '$' {
		return token{}, false, nil
	}
	delim := src[start : i+1]
	body := i + 1
	end := strings.Index(src[body:], delim)
	if end < 0 {
		return token{}, true, l.nearErr(start, len(src), "unterminated dollar-quoted string")
	}
	val := src[body : body+end]
	l.pos = body + end + len(delim)
	return token{kind: tkString, pos: start, end: l.pos, str: val}, true, nil
}

func (l *lexer) lexParam(start int) (token, *Error) {
	i := start + 1
	for i < len(l.src) && isDigit(l.src[i]) {
		i++
	}
	if i < len(l.src) && isIdentStart(l.src[i]) {
		return token{}, l.nearErr(start, i+junkLen(l.src[i:]), "trailing junk after parameter")
	}
	l.pos = i
	n, err := strconv.ParseInt(l.src[start+1:i], 10, 32)
	if err != nil || n == 0 {
		return token{}, l.nearErr(start, i, "parameter number too large")
	}
	return token{kind: tkParam, pos: start, end: i, ival: n}, nil
}

// junkLen is the byte length of the first character of s.
func junkLen(s string) int {
	_, size := utf8.DecodeRuneInString(s)
	return size
}

// lexNumber lexes integer and numeric constants with PostgreSQL 16 syntax:
// decimal integers with optional single underscores between digits,
// 0x/0o/0b prefixed integers, decimals and exponents.
func (l *lexer) lexNumber(start int) (token, *Error) {
	src := l.src
	i := start
	digits := func(i int, ok func(byte) bool) int {
		for i < len(src) {
			if ok(src[i]) {
				i++
			} else if src[i] == '_' && i+1 < len(src) && ok(src[i+1]) && i > start && ok(src[i-1]) {
				i++
			} else {
				break
			}
		}
		return i
	}
	junk := func(i int) *Error {
		if i < len(src) && isIdentStart(src[i]) {
			return l.nearErr(start, i+junkLen(src[i:]), "trailing junk after numeric literal")
		}
		return nil
	}
	// Non-decimal integers.
	if src[i] == '0' && i+1 < len(src) {
		base, name := 0, ""
		var ok func(byte) bool
		switch src[i+1] {
		case 'x', 'X':
			base, name, ok = 16, "hexadecimal", isHex
		case 'o', 'O':
			base, name, ok = 8, "octal", func(c byte) bool { return c >= '0' && c <= '7' }
		case 'b', 'B':
			base, name, ok = 2, "binary", func(c byte) bool { return c == '0' || c == '1' }
		}
		if base != 0 {
			j := i + 2
			if j < len(src) && src[j] == '_' {
				j++
			}
			if j >= len(src) || !ok(src[j]) {
				return token{}, l.nearErr(start, j, "invalid "+name+" integer")
			}
			e := digitsFrom(src, j, ok)
			if err := junk(e); err != nil {
				return token{}, err
			}
			l.pos = e
			text := src[start:e]
			v, err := strconv.ParseInt(strings.ReplaceAll(text[2:], "_", ""), base, 64)
			if err != nil {
				return token{kind: tkNumeric, pos: start, end: e, str: text}, nil
			}
			return token{kind: tkInteger, pos: start, end: e, str: text, ival: v}, nil
		}
	}
	isInt := true
	if src[i] != '.' {
		i = digits(i, isDigit)
	}
	if i < len(src) && src[i] == '.' && !(i+1 < len(src) && src[i+1] == '.') {
		isInt = false
		i++
		if i < len(src) && isDigit(src[i]) {
			i = digitsFrom(src, i, isDigit)
		}
	}
	if i < len(src) && (src[i] == 'e' || src[i] == 'E') {
		j := i + 1
		if j < len(src) && (src[j] == '+' || src[j] == '-') {
			j++
		}
		if j < len(src) && isDigit(src[j]) {
			isInt = false
			i = digitsFrom(src, j, isDigit)
		} else if j > i+1 {
			return token{}, l.nearErr(start, j, "trailing junk after numeric literal")
		}
	}
	if err := junk(i); err != nil {
		return token{}, err
	}
	l.pos = i
	text := src[start:i]
	if isInt {
		if v, err := strconv.ParseInt(strings.ReplaceAll(text, "_", ""), 10, 64); err == nil {
			return token{kind: tkInteger, pos: start, end: i, str: text, ival: v}, nil
		}
	}
	return token{kind: tkNumeric, pos: start, end: i, str: text}, nil
}

// digitsFrom scans digits accepted by ok with optional single underscores
// between them, starting at a digit.
func digitsFrom(src string, i int, ok func(byte) bool) int {
	for i < len(src) {
		if ok(src[i]) {
			i++
		} else if src[i] == '_' && i+1 < len(src) && ok(src[i+1]) && ok(src[i-1]) {
			i++
		} else {
			break
		}
	}
	return i
}

// lexOperator lexes an operator following PostgreSQL's rules: the longest
// run of operator characters, cut before any "--" or "/*", with trailing
// '+'/'-' removed unless the operator contains one of ~ ! @ # % ^ & | ` ?
// (so that "a<-1" is "a" "<" "-1").
func (l *lexer) lexOperator(start int) token {
	src := l.src
	i := start
	for i < len(src) && isOpChar(src[i]) {
		if i > start && (strings.HasPrefix(src[i:], "--") || strings.HasPrefix(src[i:], "/*")) {
			break
		}
		i++
	}
	op := src[start:i]
	if len(op) > 1 && (op[len(op)-1] == '+' || op[len(op)-1] == '-') {
		if !strings.ContainsAny(op[:len(op)-1], "~!@#%^&|`?") {
			for len(op) > 1 && (op[len(op)-1] == '+' || op[len(op)-1] == '-') {
				op = op[:len(op)-1]
			}
		}
	}
	l.pos = start + len(op)
	str := op
	if op == "!=" {
		str = "<>"
	}
	return token{kind: tkOp, pos: start, end: l.pos, str: str}
}
