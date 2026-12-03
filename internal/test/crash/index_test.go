package crash

import (
	"context"
	"fmt"
	"maps"
	"math/rand"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/s1mp0l/s1mp0l-db/internal/errs"
	"github.com/s1mp0l/s1mp0l-db/internal/sql/session"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/vfs"
	"github.com/s1mp0l/s1mp0l-db/internal/txn"
	"github.com/s1mp0l/s1mp0l-db/internal/types"
)

// Index crash test (milestone M7): concurrent SQL sessions insert, update
// (including key changes) and delete rows of tables with a primary key, a
// unique constraint and secondary indexes, attempt duplicate keys, and run
// CREATE INDEX / DROP INDEX, while a checkpointer runs; a simulated power
// loss with torn writes (sometimes followed by a crash during recovery)
// hits at a random file operation. After recovery:
//
//   - the amcheck-like verifier (catalog.VerifyIndexes) passes: every
//     B+tree is structurally valid, every heap tuple not dead to everyone
//     has exactly one matching entry in every index, every entry points to
//     a tuple with its key, and unique keys are unique among live rows;
//   - each worker's rows are exactly the state after its last acknowledged
//     transaction, or after the one in flight at the crash (workers own
//     disjoint key ranges);
//   - the indexes created/dropped by the DDL worker match its acknowledged
//     (or in-flight) DDL;
//   - index scans return the same rows as sequential scans.

const (
	ixWorkers = 3
	ixSpace   = 1000000 // worker w owns ids and unique keys [w*ixSpace, (w+1)*ixSpace)
)

var ixTables = []string{"ia", "ib"}

type ixRow struct {
	k int
	v string
}

// ixState is one worker's rows: table -> id -> row.
type ixState map[string]map[int]ixRow

func (s ixState) clone() ixState {
	out := ixState{}
	for t, rows := range s {
		out[t] = maps.Clone(rows)
	}
	return out
}

func (s ixState) equal(o ixState) bool {
	for _, t := range ixTables {
		if !maps.Equal(s[t], o[t]) {
			return false
		}
	}
	return true
}

func newIxState() ixState {
	s := ixState{}
	for _, t := range ixTables {
		s[t] = map[int]ixRow{}
	}
	return s
}

// ixProgress is a worker's (or the DDL worker's) acknowledged state and
// the state its in-flight COMMIT would produce.
type ixProgress[T any] struct {
	acked   T
	pending *T
}

func ixSetup(t testing.TB, s *session.Session) {
	for _, tb := range ixTables {
		sqlExec(t, s, fmt.Sprintf("CREATE TABLE %s (id int PRIMARY KEY, k int UNIQUE, v text, pad text)", tb))
		sqlExec(t, s, fmt.Sprintf("CREATE INDEX %s_v ON %s (v DESC, id)", tb, tb))
	}
}

// ixTxn runs one random transaction of worker w on its state cur and
// returns the new state if it committed. Statement errors that are part
// of the plan (an intended duplicate key) or retryable (deadlock) roll it
// back.
func ixTxn(s *session.Session, rng *rand.Rand, w int, cur ixState) (next ixState, committed bool, err error) {
	ctx := context.Background()
	next = cur.clone()
	exec := func(sql string) error {
		_, err := s.Exec(ctx, sql)
		return err
	}
	iso := []string{"READ COMMITTED", "REPEATABLE READ"}[rng.Intn(2)]
	if err := exec("BEGIN ISOLATION LEVEL " + iso); err != nil {
		return nil, false, err
	}
	base := w * ixSpace
	freeID := func(rows map[int]ixRow) int {
		for {
			id := base + rng.Intn(400)
			if _, ok := rows[id]; !ok {
				return id
			}
		}
	}
	freeK := func(rows map[int]ixRow) int {
		for {
			k := base + rng.Intn(400)
			used := false
			for _, r := range rows {
				used = used || r.k == k
			}
			if !used {
				return k
			}
		}
	}
	pick := func(rows map[int]ixRow) (int, bool) {
		if len(rows) == 0 {
			return 0, false
		}
		ids := slices.Sorted(maps.Keys(rows))
		return ids[rng.Intn(len(ids))], true
	}
	value := func() string { return fmt.Sprintf("v%02d-%s", rng.Intn(30), strings.Repeat("x", rng.Intn(120))) }
	dup := false
	for range 1 + rng.Intn(5) {
		tb := ixTables[rng.Intn(len(ixTables))]
		rows := next[tb]
		var sql string
		switch op := rng.Intn(10); {
		case op < 4 || len(rows) == 0:
			var vals []string
			for range 1 + rng.Intn(6) {
				id, k, v := freeID(rows), freeK(rows), value()
				rows[id] = ixRow{k: k, v: v}
				vals = append(vals, fmt.Sprintf("(%d, %d, '%s', repeat('p', %d))", id, k, v, rng.Intn(300)))
			}
			sql = fmt.Sprintf("INSERT INTO %s VALUES %s", tb, strings.Join(vals, ", "))
		case op < 6:
			id, _ := pick(rows)
			v := value()
			rows[id] = ixRow{k: rows[id].k, v: v}
			sql = fmt.Sprintf("UPDATE %s SET v = '%s' WHERE id = %d", tb, v, id)
		case op < 7: // move a row to new keys
			id, _ := pick(rows)
			r := rows[id]
			delete(rows, id)
			nid, nk := freeID(rows), freeK(rows)
			for nk == r.k {
				nk = freeK(rows)
			}
			rows[nid] = ixRow{k: nk, v: r.v}
			sql = fmt.Sprintf("UPDATE %s SET id = %d, k = %d WHERE id = %d", tb, nid, nk, id)
		case op < 8: // range update through the primary key
			lo := base + rng.Intn(400)
			hi := lo + rng.Intn(60)
			for id, r := range rows {
				if id >= lo && id <= hi {
					rows[id] = ixRow{k: r.k, v: r.v + "+"}
				}
			}
			sql = fmt.Sprintf("UPDATE %s SET v = v || '+' WHERE id BETWEEN %d AND %d", tb, lo, hi)
		case op < 9:
			id, _ := pick(rows)
			delete(rows, id)
			sql = fmt.Sprintf("DELETE FROM %s WHERE id = %d", tb, id)
		default: // a duplicate key: the transaction fails
			id, _ := pick(rows)
			if rng.Intn(2) == 0 {
				sql = fmt.Sprintf("INSERT INTO %s VALUES (%d, %d, 'dup', '')", tb, id, freeK(rows))
			} else {
				sql = fmt.Sprintf("INSERT INTO %s VALUES (%d, %d, 'dup', '')", tb, freeID(rows), rows[id].k)
			}
			dup = true
		}
		if err := exec(sql); err != nil {
			_ = exec("ROLLBACK")
			if dup && errs.CodeOf(err) == "23505" || errs.IsRetryable(err) {
				return nil, false, nil
			}
			return nil, false, fmt.Errorf("%s: %w", sql, err)
		}
		if dup {
			return nil, false, fmt.Errorf("%s: duplicate key accepted", sql)
		}
	}
	if rng.Intn(10) == 0 {
		return nil, false, exec("ROLLBACK")
	}
	return next, true, nil
}

// ixRead returns the rows of every table, split by owning worker, read
// through the primary key index, after checking that a sequential scan
// returns the same rows.
func ixRead(s *session.Session) ([]ixState, error) {
	out := make([]ixState, ixWorkers)
	for w := range out {
		out[w] = newIxState()
	}
	for _, tb := range ixTables {
		res, err := s.Exec(context.Background(), fmt.Sprintf("SELECT id, k, v FROM %s WHERE id >= 0", tb))
		if err != nil {
			return nil, err
		}
		seq, err := s.Exec(context.Background(), fmt.Sprintf("SELECT id, k, v FROM %s WHERE id + 0 >= 0", tb))
		if err != nil {
			return nil, err
		}
		a, b := fmt.Sprint(sortedRows(res[0].Rows)), fmt.Sprint(sortedRows(seq[0].Rows))
		if a != b {
			return nil, fmt.Errorf("%s: index scan and sequential scan differ:\n%s\n%s", tb, a, b)
		}
		for _, r := range res[0].Rows {
			id := int(r[0].Int4())
			w := id / ixSpace
			if w < 0 || w >= ixWorkers {
				return nil, fmt.Errorf("%s: unexpected id %d", tb, id)
			}
			out[w][tb][id] = ixRow{k: int(r[1].Int4()), v: r[2].Text()}
		}
	}
	return out, nil
}

func sortedRows(rows [][]types.Datum) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = fmt.Sprint(r[0].Int4(), r[1].Int4(), r[2].Text())
	}
	sort.Strings(out)
	return out
}

// ixDDL toggles one of the DDL worker's indexes.
var ixDDLIndexes = []struct{ name, create string }{
	{"ddl_k", "CREATE INDEX ddl_k ON ia (k DESC)"},
	{"ddl_vk", "CREATE INDEX ddl_vk ON ib (v, k)"},
	{"ddl_u", "CREATE UNIQUE INDEX ddl_u ON ia (v, id)"},
}

func ixIndexNames(s *session.Session) (map[string]bool, error) {
	res, err := s.Exec(context.Background(), "SELECT relname FROM pg_class WHERE relkind = 'i' AND relname LIKE 'ddl_%'")
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, r := range res[0].Rows {
		out[r[0].Text()] = true
	}
	return out, nil
}

func TestIndexCrash(t *testing.T) {
	seeds, rounds, maxTx := 4, 4, 60
	if testing.Short() {
		seeds, rounds, maxTx = 2, 2, 25
	}
	for seed := 1; seed <= seeds; seed++ {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			runIndexCrash(t, int64(seed), rounds, maxTx)
		})
	}
}

func runIndexCrash(t *testing.T, seed int64, rounds, maxTx int) {
	rng := rand.New(rand.NewSource(seed))
	fsys := vfs.NewMem()
	db, err := session.Open(fsys, dataDir, catalogOptions(32))
	must(t, err)
	ixSetup(t, db.NewSession())
	states := make([]ixState, ixWorkers)
	for w := range states {
		states[w] = newIxState()
	}
	ddlState := map[string]bool{}
	var totalAcked, midCrashes int64

	for round := 0; round < rounds; round++ {
		var (
			mu       sync.Mutex
			progress = make([]ixProgress[ixState], ixWorkers)
			ddl      = ixProgress[map[string]bool]{acked: maps.Clone(ddlState)}
			acked    atomic.Int64
			stop     atomic.Bool
			fsOps    atomic.Int64
			minDone  = 3 + rng.Int63n(10)
			crashAt  = 1 + rng.Int63n(int64(maxTx)*ixWorkers*40)
			crashOpt = vfs.CrashOptions{Seed: rng.Int63(), TornWrites: true}
			snapMu   sync.Mutex
			snap     *vfs.MemFS
			atCrash  []ixProgress[ixState]
			ddlCrash ixProgress[map[string]bool]
		)
		for w := range progress {
			progress[w].acked = states[w]
		}
		takeSnapshot := func() {
			snapMu.Lock()
			defer snapMu.Unlock()
			if snap != nil {
				return
			}
			// Under mu no worker is between "commit returned" and
			// "acknowledged", nor between "pending set" and COMMIT.
			mu.Lock()
			snap = fsys.Crash(crashOpt)
			atCrash = slices.Clone(progress)
			ddlCrash = ddl
			mu.Unlock()
			stop.Store(true)
		}
		fsys.SetFaultHook(func(vfs.Op, string) error {
			if acked.Load() >= minDone && fsOps.Add(1) == crashAt {
				midCrashes++
				takeSnapshot()
			}
			return nil
		})

		errc := make(chan error, ixWorkers+3)
		var wg, ddlWG sync.WaitGroup
		for w := 0; w < ixWorkers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				s := db.NewSession()
				defer s.Close()
				wrng := rand.New(rand.NewSource(seed*1000 + int64(round*ixWorkers+w)))
				for i := 0; i < maxTx && !stop.Load(); i++ {
					mu.Lock()
					cur := progress[w].acked
					mu.Unlock()
					next, ok, err := ixTxn(s, wrng, w, cur)
					if err != nil {
						if !stop.Load() {
							errc <- fmt.Errorf("worker %d: %w", w, err)
						}
						return
					}
					if !ok {
						continue
					}
					mu.Lock()
					progress[w].pending = &next
					mu.Unlock()
					res, err := s.Exec(context.Background(), "COMMIT")
					mu.Lock()
					progress[w].pending = nil
					if err == nil && res[0].Tag == "COMMIT" {
						progress[w].acked = next
						acked.Add(1)
					}
					mu.Unlock()
					if err != nil && !errs.IsRetryable(err) {
						if !stop.Load() {
							errc <- fmt.Errorf("worker %d: commit: %w", w, err)
						}
						return
					}
				}
			}()
		}
		ddlWG.Add(1)
		go func() { // DDL worker
			defer ddlWG.Done()
			s := db.NewSession()
			defer s.Close()
			drng := rand.New(rand.NewSource(seed*7777 + int64(round)))
			for !stop.Load() {
				time.Sleep(time.Duration(drng.Intn(2000)) * time.Microsecond)
				ix := ixDDLIndexes[drng.Intn(len(ixDDLIndexes))]
				mu.Lock()
				next := maps.Clone(ddl.acked)
				mu.Unlock()
				sql := "DROP INDEX " + ix.name
				if next[ix.name] {
					delete(next, ix.name)
				} else {
					sql = ix.create
					next[ix.name] = true
				}
				if _, err := s.Exec(context.Background(), "BEGIN; "+sql); err != nil {
					_, _ = s.Exec(context.Background(), "ROLLBACK")
					if !errs.IsRetryable(err) && !stop.Load() {
						errc <- fmt.Errorf("ddl: %s: %w", sql, err)
						return
					}
					continue
				}
				if drng.Intn(4) == 0 {
					if _, err := s.Exec(context.Background(), "ROLLBACK"); err != nil && !stop.Load() {
						errc <- err
						return
					}
					continue
				}
				mu.Lock()
				ddl.pending = &next
				mu.Unlock()
				_, err := s.Exec(context.Background(), "COMMIT")
				mu.Lock()
				ddl.pending = nil
				if err == nil {
					ddl.acked = next
				}
				mu.Unlock()
				if err != nil && !stop.Load() {
					errc <- fmt.Errorf("ddl: commit: %w", err)
					return
				}
			}
		}()
		bgDone := make(chan struct{})
		var bg sync.WaitGroup
		bg.Add(1)
		go func() { // checkpointer
			defer bg.Done()
			for !stop.Load() {
				select {
				case <-bgDone:
					return
				case <-time.After(time.Duration(rng.Intn(5000)) * time.Microsecond):
				}
				if err := db.Catalog().Manager().Engine().Checkpoint(false); err != nil && !stop.Load() {
					errc <- err
					return
				}
			}
		}()
		// The workers stop after maxTx transactions (or at the crash); the
		// DDL worker and the checkpointer stop at the crash.
		wg.Wait()
		takeSnapshot()
		ddlWG.Wait()
		close(bgDone)
		bg.Wait()
		fsys.SetFaultHook(nil)
		close(errc)
		for err := range errc {
			t.Fatalf("round %d: workload: %v", round, err)
		}

		// Recover from the crashed image; the old instance is abandoned.
		fsys = snap
		if rng.Intn(2) == 0 {
			fsys.SetFaultHook(vfs.FailAfter(rng.Intn(80), vfs.OpWrite, vfs.OpSync, vfs.OpSyncDir,
				vfs.OpRename, vfs.OpTruncate, vfs.OpRemove))
			if db2, err := session.Open(fsys, dataDir, catalogOptions(32)); err == nil {
				_ = db2 // abandoned
			}
			fsys.SetFaultHook(nil)
			fsys = fsys.Crash(vfs.CrashOptions{Seed: rng.Int63(), TornWrites: true})
		}
		if db, err = session.Open(fsys, dataDir, catalogOptions(32)); err != nil {
			t.Fatalf("round %d: recovery: %v", round, err)
		}
		s := db.NewSession()
		tx, err := db.Catalog().Begin(txn.ReadCommitted)
		must(t, err)
		checks, err := db.Catalog().VerifyIndexes(context.Background(), tx)
		if err != nil {
			t.Fatalf("round %d: index verification after recovery: %v", round, err)
		}
		must(t, tx.Abort())
		if len(checks) < 2*len(ixTables) {
			t.Fatalf("round %d: only %d indexes checked", round, len(checks))
		}
		got, err := ixRead(s)
		if err != nil {
			t.Fatalf("round %d: %v", round, err)
		}
		for w := range got {
			p := atCrash[w]
			switch {
			case got[w].equal(p.acked):
			case p.pending != nil && got[w].equal(*p.pending):
			default:
				t.Fatalf("round %d: worker %d: rows after recovery match neither its acknowledged nor its in-flight state", round, w)
			}
			states[w] = got[w]
		}
		names, err := ixIndexNames(s)
		must(t, err)
		if !maps.Equal(names, ddlCrash.acked) && (ddlCrash.pending == nil || !maps.Equal(names, *ddlCrash.pending)) {
			t.Fatalf("round %d: DDL indexes %v, want %v (or in flight %v)", round, names, ddlCrash.acked, ddlCrash.pending)
		}
		ddlState = names
		must(t, s.Close())
		totalAcked += acked.Load()
	}
	tx, err := db.Catalog().Begin(txn.ReadCommitted)
	must(t, err)
	checks, err := db.Catalog().VerifyIndexes(context.Background(), tx)
	must(t, err)
	must(t, tx.Abort())
	entries := 0
	for _, c := range checks {
		entries += c.Entries
	}
	must(t, db.Close())
	t.Logf("%d rounds (%d crashed amid the workload), %d acknowledged transactions, %d indexes with %d entries at the end",
		rounds, midCrashes, totalAcked, len(checks), entries)
}
