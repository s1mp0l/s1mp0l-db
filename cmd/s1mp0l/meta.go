package main

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/s1mp0l/s1mp0l-db/internal/catalog"
	"github.com/s1mp0l/s1mp0l-db/internal/sql/session"
	"github.com/s1mp0l/s1mp0l-db/internal/types"
)

const helpText = `General
  \q                     quit
  \?                     show this help
Informational
  \dt                    list tables
  \dtS                   list tables including system catalogs
  \d                     same as \dt
  \d NAME                describe table
SQL statements end with ';' and may span several lines.
`

// meta runs a backslash command; it returns false on error.
func (sh *shell) meta(cmd string) bool {
	fields := strings.Fields(cmd)
	switch fields[0] {
	case `\q`, `\quit`:
		sh.quit = true
		return true
	case `\?`, `\h`, `\help`:
		fmt.Fprint(sh.out, helpText)
		return true
	case `\dt`, `\dtS`, `\d`, `\dS`:
		system := strings.HasSuffix(fields[0], "S")
		if fields[0] == `\d` || fields[0] == `\dS` {
			if len(fields) > 1 {
				return sh.describe(fields[1])
			}
		}
		return sh.listTables(system)
	}
	fmt.Fprintf(sh.errw, "invalid command %s\nTry \\? for help.\n", fields[0])
	return false
}

// query runs catalog queries through the session (in its transaction, so
// that uncommitted DDL of an open block is visible, as with psql).
func (sh *shell) query(sql string) (*session.Result, bool) {
	r, err := sh.sess.Query(context.Background(), sql)
	if err != nil {
		sh.printError(sql, err)
		return nil, false
	}
	return r, true
}

func quoteLiteral(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

func (sh *shell) listTables(system bool) bool {
	where := "n.nspname = 'public'"
	if system {
		where = "true"
	}
	r, ok := sh.query(`SELECT n.nspname AS "Schema", c.relname AS "Name", 'table' AS "Type"
		FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relkind = 'r' AND ` + where + ` ORDER BY 1, 2`)
	if !ok {
		return false
	}
	if len(r.Rows) == 0 {
		fmt.Fprintln(sh.errw, "Did not find any relations.")
		return true
	}
	cells := make([][]string, len(r.Rows))
	for i, row := range r.Rows {
		cells[i] = []string{row[0].Text(), row[1].Text(), row[2].Text()}
	}
	printTable(sh.out, "List of relations", []string{"Schema", "Name", "Type"}, []bool{false, false, false}, cells)
	fmt.Fprintf(sh.out, "(%d row%s)\n\n", len(cells), plural(len(cells)))
	return true
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

func (sh *shell) describe(name string) bool {
	schema := ""
	if i := strings.IndexByte(name, '.'); i >= 0 {
		schema, name = name[:i], name[i+1:]
	}
	if strings.HasPrefix(name, `"`) && strings.HasSuffix(name, `"`) && len(name) >= 2 {
		name = name[1 : len(name)-1]
	} else {
		name = strings.ToLower(name)
	}
	cond := "c.relname = " + quoteLiteral(name)
	if schema != "" {
		cond += " AND n.nspname = " + quoteLiteral(schema)
	}
	r, ok := sh.query(`SELECT c.oid, n.nspname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE ` + cond + ` ORDER BY n.nspname = 'pg_catalog' DESC`)
	if !ok {
		return false
	}
	if len(r.Rows) == 0 {
		fmt.Fprintf(sh.errw, "Did not find any relation named \"%s\".\n", name)
		return false
	}
	oid, nsp := r.Rows[0][0].Int8(), r.Rows[0][1].Text()
	cols, ok := sh.query(fmt.Sprintf(`SELECT attname, atttypid, atttypmod, attnotnull, attnum
		FROM pg_attribute WHERE attrelid = %d AND NOT attisdropped ORDER BY attnum`, oid))
	if !ok {
		return false
	}
	defs, ok := sh.query(fmt.Sprintf(`SELECT adnum, adbin FROM pg_attrdef WHERE adrelid = %d`, oid))
	if !ok {
		return false
	}
	cons, ok := sh.query(fmt.Sprintf(`SELECT conname, contype, conkey, conbin, conindid FROM pg_constraint
		WHERE conrelid = %d AND contype <> 'n' ORDER BY conname`, oid))
	if !ok {
		return false
	}
	defaults := map[int32]string{}
	for _, row := range defs.Rows {
		defaults[row[0].Int4()] = row[1].Text()
	}
	names := map[int32]string{}
	var cells [][]string
	for _, row := range cols.Rows {
		nullable := ""
		if row[3].Bool() {
			nullable = "not null"
		}
		num := row[4].Int4()
		names[num] = row[0].Text()
		cells = append(cells, []string{row[0].Text(), types.FormatType(types.ID(row[1].Int8()), row[2].Int4()), nullable, defaults[num]})
	}
	printTable(sh.out, fmt.Sprintf("Table \"%s.%s\"", nsp, name), []string{"Column", "Type", "Nullable", "Default"},
		[]bool{false, false, false, false}, cells)
	var checks []string
	conType := map[int64]string{}
	for _, row := range cons.Rows {
		switch catalog.ConstraintType(row[1].Text()) {
		case catalog.ConstraintCheck:
			checks = append(checks, fmt.Sprintf("    \"%s\" CHECK (%s)", row[0].Text(), row[3].Text()))
		case catalog.ConstraintPrimaryKey, catalog.ConstraintUnique:
			conType[row[4].Int8()] = row[1].Text()
		}
	}
	idx, ok := sh.query(fmt.Sprintf(`SELECT c.relname, i.indexrelid, i.indisunique, i.indisprimary, i.indkey, i.indoption
		FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid WHERE i.indrelid = %d`, oid))
	if !ok {
		return false
	}
	var indexes []string
	for _, row := range idx.Rows {
		kind := ""
		switch {
		case row[3].Bool():
			kind = "0PRIMARY KEY, "
		case conType[row[1].Int8()] != "":
			kind = "1UNIQUE CONSTRAINT, "
		case row[2].Bool():
			kind = "2UNIQUE, "
		default:
			kind = "3"
		}
		keys, opts := strings.Fields(row[4].Text()), strings.Fields(row[5].Text())
		var colNames []string
		for i, k := range keys {
			var n, o int32
			fmt.Sscan(k, &n)
			if i < len(opts) {
				fmt.Sscan(opts[i], &o)
			}
			col := names[n]
			desc, nullsFirst := o&1 != 0, o&2 != 0
			if desc {
				col += " DESC"
			}
			if nullsFirst != desc {
				if nullsFirst {
					col += " NULLS FIRST"
				} else {
					col += " NULLS LAST"
				}
			}
			colNames = append(colNames, col)
		}
		indexes = append(indexes, fmt.Sprintf("%s%s\x00    \"%s\" %sbtree (%s)", kind[:1], row[0].Text(), row[0].Text(), kind[1:], strings.Join(colNames, ", ")))
	}
	slices.Sort(indexes)
	if len(indexes) > 0 {
		fmt.Fprintln(sh.out, "Indexes:")
		for _, ix := range indexes {
			fmt.Fprintln(sh.out, ix[strings.IndexByte(ix, 0)+1:])
		}
	}
	if len(checks) > 0 {
		fmt.Fprintln(sh.out, "Check constraints:")
		for _, c := range checks {
			fmt.Fprintln(sh.out, c)
		}
	}
	fmt.Fprintln(sh.out)
	return true
}
