package main

import (
	"slices"
	"testing"
)

func TestSplitInput(t *testing.T) {
	cases := []struct {
		in    string
		stmts []string
		rest  string
		meta  string
	}{
		{"SELECT 1;", []string{"SELECT 1;"}, "", ""},
		{"SELECT 1; SELECT 2", []string{"SELECT 1;"}, " SELECT 2", ""},
		{"SELECT ';' ;", []string{"SELECT ';' ;"}, "", ""},
		{"SELECT 'it''s;' ;x", []string{"SELECT 'it''s;' ;"}, "x", ""},
		{`SELECT E'\';' ;`, []string{`SELECT E'\';' ;`}, "", ""},
		{`SELECT "a;b" ;`, []string{`SELECT "a;b" ;`}, "", ""},
		{"SELECT 1 -- ; comment\n;", []string{"SELECT 1 -- ; comment\n;"}, "", ""},
		{"SELECT /* ; /* nested ; */ */ 1;", []string{"SELECT /* ; /* nested ; */ */ 1;"}, "", ""},
		{"SELECT $$a;b$$;", []string{"SELECT $$a;b$$;"}, "", ""},
		{"SELECT $x$a;$$;b$x$;", []string{"SELECT $x$a;$$;b$x$;"}, "", ""},
		{"SELECT $1;", []string{"SELECT $1;"}, "", ""},
		{"SELECT 'open;\n", nil, "SELECT 'open;\n", ""},
		{"  \n", nil, "", ""},
		{"\\dt\n", nil, "", `\dt`},
		{"SELECT 1;\n\\d t\nSELECT 2;", []string{"SELECT 1;"}, "", `\d t`},
		{"SELECT 1\n\\q", nil, "SELECT 1\n", `\q`},
	}
	for _, c := range cases {
		stmts, rest, meta := splitInput(c.in)
		if !slices.Equal(stmts, c.stmts) || rest != c.rest || meta != c.meta {
			t.Errorf("splitInput(%q) = %q, %q, %q; want %q, %q, %q", c.in, stmts, rest, meta, c.stmts, c.rest, c.meta)
		}
	}
}
