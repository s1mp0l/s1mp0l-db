package crash

import (
	"errors"
	"fmt"
	"io"
	"math/rand"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/s1mp0l/s1mp0l-db/internal/catalog"
	"github.com/s1mp0l/s1mp0l-db/internal/sql/ast"
	"github.com/s1mp0l/s1mp0l-db/internal/sql/parser"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/smgr"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/vfs"
	"github.com/s1mp0l/s1mp0l-db/internal/txn"
	"github.com/s1mp0l/s1mp0l-db/internal/types"
	"github.com/s1mp0l/s1mp0l-db/internal/wal"
	"github.com/s1mp0l/s1mp0l-db/internal/xlog"
)

// Catalog crash tests (milestone M5): transactional CREATE TABLE / DROP
// TABLE / INSERT through package catalog under MemFS crashes with torn
// writes (and crashes during recovery), and crashes during bootstrap.
// After recovery the catalog must be consistent with the relation files:
// every table whose CREATE committed and whose DROP did not is listed,
// has its file and exactly the rows of the committed inserts; tables of
// aborted or crashed CREATEs and committed DROPs are absent, and so are
// their files.

func catalogOptions(nbuffers int) catalog.Options {
	return catalog.Options{Txn: txn.Options{Engine: xlog.Options{
		NBuffers: nbuffers,
		WAL:      wal.Options{SegmentSize: 64 << 10, BufferSize: 32 << 10},
	}}}
}

func openCatalog(t testing.TB, fsys vfs.FS) *catalog.Catalog {
	t.Helper()
	c, err := catalog.Open(fsys, dataDir, catalogOptions(32))
	if err != nil {
		t.Fatalf("open/recovery: %v", err)
	}
	return c
}

// ddlKind is the kind of a catalog crash-test transaction.
type ddlKind int

const (
	ddlCreate     ddlKind = iota + 1 // CREATE TABLE + INSERT k rows
	ddlInsert                        // INSERT k rows into an existing table
	ddlDrop                          // DROP TABLE
	ddlCreateDrop                    // CREATE, INSERT, DROP in one transaction
)

// ddlIntent is what a transaction attempts; worker and seq order a
// worker's transactions.
type ddlIntent struct {
	kind   ddlKind
	table  string
	rows   int
	worker int
	seq    int
}

// tableModel maps table name -> number of rows.
type tableModel map[string]int

func (m tableModel) apply(in ddlIntent) {
	switch in.kind {
	case ddlCreate:
		m[in.table] = in.rows
	case ddlInsert:
		m[in.table] += in.rows
	case ddlDrop:
		delete(m, in.table)
	}
}

func createSpec(t testing.TB, name string) *catalog.TableSpec {
	stmt, err := parser.Parse("CREATE TABLE " + name + " (id bigint PRIMARY KEY, pad text NOT NULL DEFAULT 'x', CHECK (id >= 0))")
	must(t, err)
	spec, err := catalog.SpecFromAST(stmt.(*ast.CreateTableStmt))
	must(t, err)
	return spec
}

// runDDLTxn runs one transaction of intent in; noteXID registers its XID
// before it writes anything. commit=false rolls it back.
func runDDLTxn(t testing.TB, c *catalog.Catalog, in ddlIntent, commit bool, rng *rand.Rand, noteXID func(uint64)) error {
	tx, err := c.Begin(txn.ReadCommitted)
	if err != nil {
		return err
	}
	xid, err := tx.AssignXID()
	if err != nil {
		return err
	}
	noteXID(xid)
	insert := func(d *catalog.TableDesc) error {
		tbl, err := c.OpenTable(d)
		if err != nil {
			return err
		}
		rows := make([][]types.Datum, in.rows)
		for i := range rows {
			rows[i] = []types.Datum{types.NewInt8(rng.Int63()), types.NewText(padding(50+rng.Intn(300), 'a'))}
		}
		return tbl.InsertRows(bgCtx, tx, rows...)
	}
	switch in.kind {
	case ddlCreate, ddlCreateDrop:
		d, _, err := c.CreateTable(bgCtx, tx, createSpec(t, in.table))
		if err == nil {
			err = insert(d)
		}
		if err == nil && in.kind == ddlCreateDrop {
			_, err = c.DropTable(bgCtx, tx, "", in.table, false)
		}
		if err != nil {
			return err
		}
	case ddlInsert:
		d, err := c.LookupTable(bgCtx, tx, "", in.table)
		if err == nil {
			err = insert(d)
		}
		if err != nil {
			return err
		}
	case ddlDrop:
		if _, err := c.DropTable(bgCtx, tx, "", in.table, false); err != nil {
			return err
		}
	}
	if !commit {
		return tx.Abort()
	}
	return tx.Commit()
}

// verifyCatalog checks that the catalog matches want exactly and is
// consistent with the relation files.
func verifyCatalog(t testing.TB, c *catalog.Catalog, want tableModel) error {
	tx, err := c.Begin(txn.ReadCommitted)
	if err != nil {
		return err
	}
	defer tx.Abort()
	list, err := c.ListTables(bgCtx, tx, false)
	if err != nil {
		return err
	}
	var names []string
	files := map[smgr.RelFileID]bool{}
	for _, ti := range list {
		names = append(names, ti.Name)
	}
	var wantNames []string
	for n := range want {
		wantNames = append(wantNames, n)
	}
	sort.Strings(wantNames)
	if !slices.Equal(names, wantNames) {
		return fmt.Errorf("tables %v, want %v", names, wantNames)
	}
	sm := c.Manager().Engine().Smgr()
	for _, name := range names {
		d, err := c.LookupTable(bgCtx, tx, "", name)
		if err != nil {
			return err
		}
		if len(d.Columns) != 2 || len(d.Checks) != 1 || d.Columns[1].DefaultText == "" {
			return fmt.Errorf("table %s: bad descriptor %+v", name, d)
		}
		files[d.RelFileNode] = true
		if len(d.Indexes) != 1 {
			return fmt.Errorf("table %s: %d indexes, want 1 (primary key)", name, len(d.Indexes))
		}
		for _, ix := range d.Indexes {
			files[ix.RelFileNode] = true
		}
		if err := checkDiskPages(sm, d.RelFileNode); err != nil {
			return fmt.Errorf("table %s: %w", name, err)
		}
		tbl, err := c.OpenTable(d)
		if err != nil {
			return fmt.Errorf("table %s: %w", name, err)
		}
		sc, err := tbl.Scan(bgCtx, tx, nil)
		if err != nil {
			return err
		}
		n := 0
		for {
			_, err := sc.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return err
			}
			n++
		}
		if n != want[name] {
			return fmt.Errorf("table %s has %d rows, want %d", name, n, want[name])
		}
		if _, err := c.VerifyTableIndexes(bgCtx, tx, "", name); err != nil {
			return err
		}
	}
	rels, err := sm.ListRels()
	if err != nil {
		return err
	}
	for _, r := range rels {
		if uint32(r) >= catalog.FirstNormalOID && !files[r] {
			return fmt.Errorf("orphaned relation file %d", r)
		}
	}
	return nil
}

// TestCatalogCrash runs concurrent CREATE/INSERT/DROP transactions (some
// rolled back) with a concurrent checkpointer, crashes at a random file
// operation with torn writes (sometimes again during recovery), recovers
// and checks the catalog against the committed transactions, for several
// rounds per seed.
func TestCatalogCrash(t *testing.T) {
	seeds, rounds, maxTx := 16, 3, 40
	if testing.Short() {
		seeds, rounds, maxTx = 4, 2, 20
	}
	for seed := range seeds {
		t.Run(fmt.Sprint(seed), func(t *testing.T) { runCatalogCrash(t, int64(seed), rounds, maxTx) })
	}
}

func runCatalogCrash(t *testing.T, seed int64, rounds, maxTx int) {
	const workers = 3
	rng := rand.New(rand.NewSource(seed))
	fsys := vfs.NewMem()
	c := openCatalog(t, fsys)
	base := tableModel{}
	nextTable := 0
	var totalCommitted, totalAttempts, midCrashes int
	for round := 0; round < rounds; round++ {
		var (
			mu       sync.Mutex
			intents  = map[uint64]ddlIntent{}
			acked    = map[uint64]bool{}
			stop     atomic.Bool
			done     atomic.Int64
			fsOps    atomic.Int64
			minDone  = 3 + rng.Int63n(10)
			crashAt  = 1 + rng.Int63n(int64(maxTx)*workers*40)
			crashOpt = vfs.CrashOptions{Seed: rng.Int63(), TornWrites: true}
			snapMu   sync.Mutex
			snap     *vfs.MemFS
			ackedAt  map[uint64]bool
			present  map[uint64]ddlIntent
		)
		takeSnapshot := func() {
			snapMu.Lock()
			defer snapMu.Unlock()
			if snap != nil {
				return
			}
			mu.Lock()
			ackedAt = make(map[uint64]bool, len(acked))
			for x := range acked {
				ackedAt[x] = true
			}
			mu.Unlock()
			snap = fsys.Crash(crashOpt)
			mu.Lock()
			present = make(map[uint64]ddlIntent, len(intents))
			for x, in := range intents {
				present[x] = in
			}
			mu.Unlock()
			stop.Store(true)
		}
		fsys.SetFaultHook(func(vfs.Op, string) error {
			if done.Load() >= minDone && fsOps.Add(1) == crashAt {
				midCrashes++
				takeSnapshot()
			}
			return nil
		})

		// Each worker owns the tables it creates; split the existing ones.
		owned := make([][]string, workers)
		existing := make([]string, 0, len(base))
		for n := range base {
			existing = append(existing, n)
		}
		sort.Strings(existing)
		for i, n := range existing {
			owned[i%workers] = append(owned[i%workers], n)
		}
		names := make(chan string, workers*maxTx)
		for range workers * maxTx {
			names <- fmt.Sprintf("t%d", nextTable)
			nextTable++
		}

		errc := make(chan error, workers+1)
		var wg sync.WaitGroup
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				wrng := rand.New(rand.NewSource(seed*1000 + int64(round*workers+w)))
				mine := owned[w]
				for i := 0; i < maxTx && !stop.Load(); i++ {
					in := ddlIntent{worker: w, seq: i, rows: 1 + wrng.Intn(40)}
					switch p := wrng.Intn(10); {
					case len(mine) == 0 || p < 4:
						in.kind, in.table = ddlCreate, <-names
					case p < 7:
						in.kind, in.table = ddlInsert, mine[wrng.Intn(len(mine))]
					case p < 9:
						in.kind, in.table = ddlDrop, mine[wrng.Intn(len(mine))]
					default:
						in.kind, in.table = ddlCreateDrop, <-names
					}
					commit := wrng.Intn(5) != 0
					var xid uint64
					err := runDDLTxn(t, c, in, commit, wrng, func(x uint64) {
						xid = x
						mu.Lock()
						intents[x] = in
						mu.Unlock()
					})
					if err != nil {
						if !stop.Load() {
							errc <- fmt.Errorf("worker %d: %v: %w", w, in, err)
						}
						return
					}
					done.Add(1)
					if !commit {
						continue
					}
					mu.Lock()
					acked[xid] = true
					mu.Unlock()
					switch in.kind {
					case ddlCreate:
						mine = append(mine, in.table)
					case ddlDrop:
						mine = slices.DeleteFunc(mine, func(s string) bool { return s == in.table })
					}
				}
			}()
		}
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
				if err := c.Manager().Engine().Checkpoint(false); err != nil && !stop.Load() {
					errc <- err
					return
				}
			}
		}()
		wg.Wait()
		close(bgDone)
		bg.Wait()
		takeSnapshot()
		fsys.SetFaultHook(nil)
		close(errc)
		for err := range errc {
			t.Fatalf("round %d: workload: %v", round, err)
		}

		// Recover from the crashed image; the old catalog is abandoned.
		fsys = snap
		if rng.Intn(2) == 0 {
			fsys.SetFaultHook(vfs.FailAfter(rng.Intn(80), vfs.OpWrite, vfs.OpSync, vfs.OpSyncDir,
				vfs.OpRename, vfs.OpTruncate, vfs.OpRemove))
			if c2, err := catalog.Open(fsys, dataDir, catalogOptions(32)); err == nil {
				_ = c2 // abandoned
			}
			fsys.SetFaultHook(nil)
			fsys = fsys.Crash(vfs.CrashOptions{Seed: rng.Int63(), TornWrites: true})
		}
		c = openCatalog(t, fsys)

		// Expected state: base + committed transactions in each worker's
		// order (workers touch disjoint tables).
		var committed []ddlIntent
		for x, in := range present {
			st, err := c.Manager().Status(x)
			must(t, err)
			switch st {
			case txn.XidInProgress:
				t.Fatalf("round %d: xid %d in progress after recovery", round, x)
			case txn.XidCommitted:
				committed = append(committed, in)
			default:
				if ackedAt[x] {
					t.Fatalf("round %d: acknowledged commit of xid %d (%v) lost", round, x, in)
				}
			}
		}
		sort.Slice(committed, func(i, j int) bool {
			a, b := committed[i], committed[j]
			return a.worker < b.worker || a.worker == b.worker && a.seq < b.seq
		})
		want := tableModel{}
		for n, r := range base {
			want[n] = r
		}
		for _, in := range committed {
			want.apply(in)
		}
		if err := verifyCatalog(t, c, want); err != nil {
			t.Fatalf("round %d (seed %d): after recovery: %v", round, seed, err)
		}
		base = want
		totalCommitted += len(committed)
		totalAttempts += len(present)
	}
	must(t, c.Close())
	t.Logf("%d rounds (%d crashed amid the workload): %d transactions, %d committed after recovery, %d tables at the end",
		rounds, midCrashes, totalAttempts, totalCommitted, len(base))
}

// TestCatalogBootstrapCrash crashes at every k-th file operation of the
// bootstrap of a new cluster (with torn writes, sometimes crashing again
// while recovering), then opens the crashed image: the catalog must be
// complete and usable.
func TestCatalogBootstrapCrash(t *testing.T) {
	// Count the file operations of a full bootstrap.
	var total atomic.Int64
	{
		fsys := vfs.NewMem()
		fsys.SetFaultHook(func(vfs.Op, string) error { total.Add(1); return nil })
		c := openCatalog(t, fsys)
		fsys.SetFaultHook(nil)
		must(t, c.Close())
	}
	step := int64(1)
	if testing.Short() {
		step = max(1, total.Load()/40)
	}
	rng := rand.New(rand.NewSource(1))
	n := 0
	for at := int64(1); at <= total.Load(); at += step {
		n++
		fsys := vfs.NewMem()
		var ops atomic.Int64
		var snap *vfs.MemFS
		var once sync.Once
		seed := rng.Int63()
		fsys.SetFaultHook(func(vfs.Op, string) error {
			if ops.Add(1) == at {
				once.Do(func() { snap = fsys.Crash(vfs.CrashOptions{Seed: seed, TornWrites: true}) })
			}
			return nil
		})
		if c, err := catalog.Open(fsys, dataDir, catalogOptions(32)); err == nil {
			_ = c // abandoned
		}
		if snap == nil {
			t.Fatalf("crash point %d not reached", at)
		}
		fsys = snap
		if rng.Intn(2) == 0 {
			// Crash again during recovery / the repeated bootstrap.
			again := 1 + rng.Int63n(total.Load())
			var ops2 atomic.Int64
			var snap2 *vfs.MemFS
			var once2 sync.Once
			seed2 := rng.Int63()
			fsys.SetFaultHook(func(vfs.Op, string) error {
				if ops2.Add(1) == again {
					once2.Do(func() { snap2 = fsys.Crash(vfs.CrashOptions{Seed: seed2, TornWrites: true}) })
				}
				return nil
			})
			if c, err := catalog.Open(fsys, dataDir, catalogOptions(32)); err == nil {
				_ = c
			}
			fsys.SetFaultHook(nil)
			if snap2 != nil {
				fsys = snap2
			}
		}
		c := openCatalog(t, fsys)
		if err := verifyBootstrap(t, c); err != nil {
			t.Fatalf("crash at op %d of %d: %v", at, total.Load(), err)
		}
		must(t, c.Close())
		// And once more after a clean shutdown.
		c = openCatalog(t, fsys)
		must(t, verifyCatalog(t, c, tableModel{"t": 3}))
		must(t, c.Close())
	}
	t.Logf("%d crash points of %d file operations", n, total.Load())
}

// verifyBootstrap checks that the catalogs are complete (each catalog row
// and the pg_type / pg_namespace rows exactly once) and that DDL works.
func verifyBootstrap(t testing.TB, c *catalog.Catalog) error {
	tx, err := c.Begin(txn.ReadCommitted)
	if err != nil {
		return err
	}
	list, err := c.ListTables(bgCtx, tx, true)
	if err != nil {
		return err
	}
	var names []string
	for _, ti := range list {
		names = append(names, ti.Name)
	}
	want := []string{"pg_attrdef", "pg_attribute", "pg_class", "pg_constraint", "pg_database", "pg_index", "pg_namespace", "pg_type"}
	if !slices.Equal(names, want) {
		return fmt.Errorf("catalogs %v", names)
	}
	counts := map[string]int{"pg_type": 7, "pg_namespace": 2, "pg_database": 1, "pg_class": 8, "pg_attribute": 46}
	for name, n := range counts {
		d, err := c.LookupTable(bgCtx, tx, "", name)
		if err != nil {
			return err
		}
		tbl, err := c.OpenTable(d)
		if err != nil {
			return err
		}
		sc, err := tbl.Scan(bgCtx, tx, nil)
		if err != nil {
			return err
		}
		got := 0
		for {
			if _, err := sc.Next(); errors.Is(err, io.EOF) {
				break
			} else if err != nil {
				return err
			}
			got++
		}
		if got != n {
			return fmt.Errorf("%s has %d rows, want %d", name, got, n)
		}
	}
	d, _, err := c.CreateTable(bgCtx, tx, createSpec(t, "t"))
	if err != nil {
		return err
	}
	tbl, err := c.OpenTable(d)
	if err != nil {
		return err
	}
	for i := range 3 {
		if err := tbl.InsertRows(bgCtx, tx, []types.Datum{types.NewInt8(int64(i)), types.NewText("p")}); err != nil {
			return err
		}
	}
	return tx.Commit()
}
