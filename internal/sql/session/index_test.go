package session

import (
	"context"
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"testing"

	"github.com/s1mp0l/s1mp0l-db/internal/txn"
	"github.com/s1mp0l/s1mp0l-db/internal/types"
)

// rowStrings renders result rows as sorted strings.
func rowStrings(rows [][]types.Datum) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		parts := make([]string, len(r))
		for j, d := range r {
			if d.IsNull() {
				parts[j] = "NULL"
			} else {
				parts[j] = types.Format(d)
			}
		}
		out[i] = strings.Join(parts, "|")
	}
	slices.Sort(out)
	return out
}

// verifyIndexes runs the amcheck-like index verification on every table.
func verifyIndexes(t testing.TB, db *DB) {
	t.Helper()
	tx, err := db.Catalog().Begin(txn.ReadCommitted)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Abort()
	if _, err := db.Catalog().VerifyIndexes(context.Background(), tx); err != nil {
		t.Fatal(err)
	}
}

// TestIndexScanDifferential compares index scans with sequential scans: a
// table with several indexes (ascending, descending, NULLS FIRST/LAST,
// multi-column, int4/int8/text/varchar keys, NULLs and duplicates) and an
// unindexed copy receive the same random modifications, and random
// conjunctions of comparisons, BETWEEN and IS NULL return the same rows
// from both, inside and outside transactions with uncommitted changes.
func TestIndexScanDifferential(t *testing.T) {
	rounds, queries := 6, 150
	if testing.Short() {
		rounds, queries = 3, 60
	}
	db := openDB(t)
	s := db.NewSession()
	defer s.Close()
	rng := rand.New(rand.NewSource(7))
	nextID := 0
	const cols = "id int, a int, b bigint, c text, d varchar(5)"
	mustExec(t, s, "CREATE TABLE ti ("+cols+")")
	mustExec(t, s, "CREATE TABLE ts ("+cols+")")
	for _, ix := range []string{"(id)", "(a)", "(b DESC)", "(c, a NULLS FIRST)", "(a DESC NULLS LAST, b)", "(d)", "(b, c DESC, a)"} {
		mustExec(t, s, "CREATE INDEX ON ti "+ix)
	}
	mustExec(t, s, "CREATE UNIQUE INDEX ON ti (id)")
	val := func(col string) string {
		if rng.Intn(8) == 0 {
			return "NULL"
		}
		switch col {
		case "id":
			return fmt.Sprint(rng.Intn(nextID + 5))
		case "a":
			return fmt.Sprint(rng.Intn(30) - 5)
		case "b":
			if rng.Intn(10) == 0 {
				return fmt.Sprint(int64(rng.Intn(5)) * 3000000000)
			}
			return fmt.Sprint(rng.Intn(50))
		case "c":
			return fmt.Sprintf("'%c%d'", 'a'+rune(rng.Intn(5)), rng.Intn(3))
		default:
			return fmt.Sprintf("'%c'", 'p'+rune(rng.Intn(6)))
		}
	}
	insert := func(n int) {
		var rows []string
		for range n {
			rows = append(rows, fmt.Sprintf("(%d, %s, %s, %s, %s)", nextID, val("a"), val("b"), val("c"), val("d")))
			nextID++
		}
		v := strings.Join(rows, ", ")
		mustExec(t, s, "INSERT INTO ti VALUES "+v+"; INSERT INTO ts VALUES "+v)
	}
	ops := []string{"=", "<", "<=", ">", ">="}
	atom := func() string {
		col := []string{"id", "a", "b", "c", "d"}[rng.Intn(5)]
		switch rng.Intn(8) {
		case 0:
			return col + " IS NULL"
		case 1:
			return fmt.Sprintf("%s BETWEEN %s AND %s", col, val(col), val(col))
		case 2:
			return fmt.Sprintf("%s %s %s", val(col), ops[rng.Intn(len(ops))], col)
		case 3:
			if col == "a" || col == "id" {
				return fmt.Sprintf("%s %s %d", col, ops[rng.Intn(len(ops))], (rng.Intn(3)-1)*5000000000)
			}
		}
		v := val(col)
		if col == "id" {
			v = fmt.Sprint(rng.Intn(nextID + 5))
		}
		return fmt.Sprintf("%s %s %s", col, ops[rng.Intn(len(ops))], v)
	}
	where := func() string {
		n := 1 + rng.Intn(3)
		parts := make([]string, n)
		for i := range parts {
			parts[i] = atom()
		}
		return strings.Join(parts, " AND ")
	}
	indexScans := 0
	check := func(w string) {
		t.Helper()
		got := mustExec(t, s, "SELECT * FROM ti WHERE "+w)
		want := mustExec(t, s, "SELECT * FROM ts WHERE "+w)
		g, wa := rowStrings(got.Rows), rowStrings(want.Rows)
		if !slices.Equal(g, wa) {
			plan := mustExec(t, s, "EXPLAIN SELECT * FROM ti WHERE "+w)
			t.Fatalf("WHERE %s:\nindex: %v\nseq:   %v\nplan: %v", w, g, wa, rowStrings(plan.Rows))
		}
		plan := mustExec(t, s, "EXPLAIN SELECT * FROM ti WHERE "+w)
		if strings.Contains(fmt.Sprint(plan.Rows), "Index Scan") {
			indexScans++
		}
	}
	insert(300)
	for round := range rounds {
		for range queries {
			check(where())
		}
		// Modify both tables the same way (the indexed one through its
		// index paths), sometimes inside a transaction that is checked
		// before it ends.
		inTx := round%2 == 1
		if inTx {
			mustExec(t, s, "BEGIN")
		}
		for range 5 {
			w := where()
			switch rng.Intn(3) {
			case 0:
				mustExec(t, s, "UPDATE ti SET a = a + 1, c = c || 'x' WHERE "+w+"; UPDATE ts SET a = a + 1, c = c || 'x' WHERE "+w)
			case 1:
				mustExec(t, s, "DELETE FROM ti WHERE "+w+"; DELETE FROM ts WHERE "+w)
			default:
				insert(20)
			}
		}
		if inTx {
			for range queries / 3 {
				check(where())
			}
			if rng.Intn(2) == 0 {
				mustExec(t, s, "ROLLBACK")
			} else {
				mustExec(t, s, "COMMIT")
			}
		}
		verifyIndexes(t, db)
	}
	if indexScans < rounds*queries/4 {
		t.Errorf("only %d of the queries used an index scan", indexScans)
	}
	t.Logf("%d queries used index scans", indexScans)
}
