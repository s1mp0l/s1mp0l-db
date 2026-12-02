package crash

import (
	"context"
	"fmt"
	"math/rand"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/s1mp0l/s1mp0l-db/internal/errs"
	"github.com/s1mp0l/s1mp0l-db/internal/sql/session"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/vfs"
	"github.com/s1mp0l/s1mp0l-db/internal/txn"
)

// SQL crash test (milestone M5): random DDL and DML through SQL sessions
// (autocommit statements, committed and rolled-back blocks), then a
// simulated power loss with torn writes while another session has an
// uncommitted transaction open. After recovery the database, queried
// through SQL, must contain exactly the committed state: every committed
// table with exactly its committed rows, no table or row of a rolled-back
// or unfinished transaction. Several rounds crash the recovered database
// again.

// sqlModel is the expected committed state: table -> id -> val.
type sqlModel map[string]map[int]int

func sqlExec(t testing.TB, s *session.Session, sql string) []*session.Result {
	t.Helper()
	res, err := s.Exec(context.Background(), sql)
	if err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return res
}

// sqlWorkload applies one random operation in s and updates model if it
// commits. nextTable numbers new tables.
func sqlWorkload(t testing.TB, s *session.Session, rng *rand.Rand, model sqlModel, nextTable *int) {
	tables := make([]string, 0, len(model))
	for n := range model {
		tables = append(tables, n)
	}
	sort.Strings(tables)
	pick := func() string { return tables[rng.Intn(len(tables))] }
	insertSQL := func(table string, rows map[int]int) string {
		var vals []string
		for i := 0; i < 1+rng.Intn(40); i++ {
			id := rng.Intn(100000)
			if _, dup := rows[id]; dup {
				continue
			}
			v := rng.Intn(1000)
			rows[id] = v
			vals = append(vals, fmt.Sprintf("(%d, %d, repeat('p', %d))", id, v, rng.Intn(200)))
		}
		if len(vals) == 0 {
			return "SELECT 1"
		}
		return fmt.Sprintf("INSERT INTO %s VALUES %s", table, strings.Join(vals, ", "))
	}
	op := rng.Intn(10)
	switch {
	case len(tables) == 0:
		op = 0
	case op == 9 && len(tables) < 4:
		op = 1 // keep a few tables around
	}
	switch {
	case op == 0: // CREATE (+ INSERT) committed, rolled back, or in one block
		name := fmt.Sprintf("t%d", *nextTable)
		*nextTable++
		rows := map[int]int{}
		commit := rng.Intn(4) != 0
		sql := fmt.Sprintf("BEGIN; CREATE TABLE %s (id int PRIMARY KEY, val int NOT NULL CHECK (val >= 0), pad text DEFAULT ''); %s; ",
			name, insertSQL(name, rows))
		if commit {
			sqlExec(t, s, sql+"COMMIT")
			model[name] = rows
		} else {
			sqlExec(t, s, sql+"ROLLBACK")
		}
	case op <= 3: // autocommit INSERT
		name := pick()
		rows := model[name]
		next := map[int]int{}
		for k, v := range rows {
			next[k] = v
		}
		sqlExec(t, s, insertSQL(name, next))
		model[name] = next
	case op <= 5: // UPDATE, maybe in a rolled-back block
		name := pick()
		m := 2 + rng.Intn(4)
		r := rng.Intn(m)
		sql := fmt.Sprintf("UPDATE %s SET val = val + 7 WHERE id %% %d = %d", name, m, r)
		if rng.Intn(3) == 0 {
			sqlExec(t, s, "BEGIN; "+sql+"; ROLLBACK")
			return
		}
		sqlExec(t, s, sql)
		for id, v := range model[name] {
			if id%m == r {
				model[name][id] = v + 7
			}
		}
	case op <= 7: // DELETE
		name := pick()
		m := 3 + rng.Intn(5)
		r := rng.Intn(m)
		sqlExec(t, s, fmt.Sprintf("DELETE FROM %s WHERE id %% %d = %d", name, m, r))
		for id := range model[name] {
			if id%m == r {
				delete(model[name], id)
			}
		}
	case op == 8: // a failing statement in a block: nothing of the block survives
		name := pick()
		_, err := s.Exec(context.Background(), fmt.Sprintf("BEGIN; UPDATE %s SET val = 0; INSERT INTO %s VALUES (-1, -1)", name, name))
		if errs.CodeOf(err) != "23514" {
			t.Fatalf("expected check violation, got %v", err)
		}
		sqlExec(t, s, "COMMIT")
	default: // DROP
		name := pick()
		sqlExec(t, s, "DROP TABLE "+name)
		delete(model, name)
	}
}

// verifySQL checks the database against model through SQL.
func verifySQL(t testing.TB, s *session.Session, model sqlModel, maxTable int) error {
	res, err := s.Exec(context.Background(), "SELECT c.relname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = 'public' AND c.relkind = 'r' ORDER BY 1")
	if err != nil {
		return err
	}
	var got []string
	for _, r := range res[0].Rows {
		got = append(got, r[0].Text())
	}
	var want []string
	for n := range model {
		want = append(want, n)
	}
	sort.Strings(want)
	if !slices.Equal(got, want) {
		return fmt.Errorf("tables %v, want %v", got, want)
	}
	for name, rows := range model {
		res, err := s.Exec(context.Background(), "SELECT id, val FROM "+name+" ORDER BY id")
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		if len(res[0].Rows) != len(rows) {
			return fmt.Errorf("%s: %d rows, want %d", name, len(res[0].Rows), len(rows))
		}
		for _, r := range res[0].Rows {
			id, val := int(r[0].Int4()), int(r[1].Int4())
			if w, ok := rows[id]; !ok || w != val {
				return fmt.Errorf("%s: row (%d, %d) unexpected (want present=%v val=%d)", name, id, val, ok, w)
			}
		}
	}
	for i := 0; i < maxTable; i++ {
		name := fmt.Sprintf("t%d", i)
		if _, ok := model[name]; ok {
			continue
		}
		if _, err := s.Exec(context.Background(), "SELECT * FROM "+name); errs.CodeOf(err) != errs.UndefinedTable {
			return fmt.Errorf("dropped/uncommitted table %s: %v", name, err)
		}
	}
	return nil
}

func TestSQLCrash(t *testing.T) {
	seeds, rounds, ops := 8, 4, 80
	if testing.Short() {
		seeds, rounds, ops = 2, 2, 25
	}
	for seed := 1; seed <= seeds; seed++ {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			rng := rand.New(rand.NewSource(int64(seed)))
			fsys := vfs.NewMem()
			db, err := session.Open(fsys, dataDir, catalogOptions(32))
			must(t, err)
			model := sqlModel{}
			nextTable := 0
			for round := 0; round < rounds; round++ {
				s := db.NewSession()
				if err := verifySQL(t, s, model, nextTable); err != nil {
					t.Fatalf("round %d after recovery: %v", round, err)
				}
				if err := verifyAllIndexes(db); err != nil {
					t.Fatalf("round %d after recovery: %v", round, err)
				}
				for i := 0; i < ops; i++ {
					sqlWorkload(t, s, rng, model, &nextTable)
				}
				if err := verifySQL(t, s, model, nextTable); err != nil {
					t.Fatalf("round %d before crash: %v", round, err)
				}
				// An uncommitted transaction (DDL and DML) is open at the crash.
				open := db.NewSession()
				name := fmt.Sprintf("t%d", nextTable)
				nextTable++
				sqlExec(t, open, "BEGIN; CREATE TABLE "+name+" (id int, val int); INSERT INTO "+name+" VALUES (1, 1)")
				for n := range model {
					sqlExec(t, open, "INSERT INTO "+n+" VALUES (-5, 5); UPDATE "+n+" SET val = val + 1000")
					break
				}
				crashed := fsys.Crash(vfs.CrashOptions{Seed: rng.Int63(), TornWrites: true})
				// The old instance is abandoned, as after a power loss.
				fsys = crashed
				if db, err = session.Open(fsys, dataDir, catalogOptions(32)); err != nil {
					t.Fatalf("round %d: recovery: %v", round, err)
				}
			}
			s := db.NewSession()
			if err := verifySQL(t, s, model, nextTable); err != nil {
				t.Fatalf("final: %v", err)
			}
			total := 0
			for _, rows := range model {
				total += len(rows)
			}
			t.Logf("%d tables, %d rows after %d crashes", len(model), total, rounds)
			must(t, s.Close())
			must(t, db.Close())
		})
	}
}

// verifyAllIndexes runs the index verifier (catalog.VerifyIndexes) on every
// table.
func verifyAllIndexes(db *session.DB) error {
	tx, err := db.Catalog().Begin(txn.ReadCommitted)
	if err != nil {
		return err
	}
	defer tx.Abort()
	_, err = db.Catalog().VerifyIndexes(context.Background(), tx)
	return err
}
