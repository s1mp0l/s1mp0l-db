package main

import "strings"

// splitInput splits buffered input into complete statements (each ending
// with a ';' outside quotes, dollar quotes and comments), the incomplete
// rest, and a meta-command (a line starting with '\' outside quotes; it
// ends the scan, and the text before it stays pending, as in psql).
func splitInput(src string) (stmts []string, rest string, meta string) {
	start := 0
	i := 0
	n := len(src)
	atLineStart := true
	for i < n {
		c := src[i]
		if atLineStart && c == '\\' {
			end := strings.IndexByte(src[i:], '\n')
			if end < 0 {
				end = n - i
			}
			rest = src[start:i]
			if strings.TrimSpace(rest) == "" {
				rest = ""
			}
			return stmts, rest, strings.TrimSpace(src[i : i+end])
		}
		atLineStart = false
		switch {
		case c == '\n':
			atLineStart = true
			i++
		case c == '\'':
			// E'...' strings allow backslash escapes.
			escapes := i > 0 && (src[i-1] == 'e' || src[i-1] == 'E') && (i < 2 || !isIdent(src[i-2]))
			i = skipQuoted(src, i+1, '\'', escapes)
		case c == '"':
			i = skipQuoted(src, i+1, '"', false)
		case c == '-' && i+1 < n && src[i+1] == '-':
			for i < n && src[i] != '\n' {
				i++
			}
		case c == '/' && i+1 < n && src[i+1] == '*':
			depth := 0
			for i < n {
				if strings.HasPrefix(src[i:], "/*") {
					depth++
					i += 2
				} else if strings.HasPrefix(src[i:], "*/") {
					depth--
					i += 2
					if depth == 0 {
						break
					}
				} else {
					i++
				}
			}
		case c == '$' && (i == 0 || !isIdent(src[i-1])):
			if tag, ok := dollarTag(src[i:]); ok {
				end := strings.Index(src[i+len(tag):], tag)
				if end < 0 {
					i = n
				} else {
					i += len(tag) + end + len(tag)
				}
			} else {
				i++
			}
		case c == ';':
			i++
			stmts = append(stmts, src[start:i])
			start = i
		default:
			i++
		}
	}
	rest = src[start:]
	if strings.TrimSpace(rest) == "" {
		rest = ""
	}
	return stmts, rest, ""
}

func isIdent(c byte) bool {
	return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c >= 0x80
}

// skipQuoted returns the index after the closing quote (doubled quotes
// escape it), or len(src) if unterminated.
func skipQuoted(src string, i int, q byte, backslash bool) int {
	for i < len(src) {
		switch {
		case backslash && src[i] == '\\':
			i += 2
		case src[i] == q:
			if i+1 < len(src) && src[i+1] == q {
				i += 2
				continue
			}
			return i + 1
		default:
			i++
		}
	}
	return len(src)
}

// dollarTag returns the $tag$ at the start of s.
func dollarTag(s string) (string, bool) {
	for j := 1; j < len(s); j++ {
		c := s[j]
		if c == '$' {
			return s[:j+1], true
		}
		if !isIdent(c) || (j == 1 && c >= '0' && c <= '9') {
			return "", false
		}
	}
	return "", false
}
