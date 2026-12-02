package crash

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/s1mp0l/s1mp0l-db/internal/access/heap"
	"github.com/s1mp0l/s1mp0l-db/internal/access/table"
	"github.com/s1mp0l/s1mp0l-db/internal/errs"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/smgr"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/vfs"
	"github.com/s1mp0l/s1mp0l-db/internal/txn"
	"github.com/s1mp0l/s1mp0l-db/internal/types"
)

// Transactional bank-transfer crash tests (milestone M4): accounts live in
// a table accessed through package table; transfers run concurrently as
// two UPDATE balance = balance -/+ amount statements, retried on
// serialization failures and deadlocks. After a crash and recovery the
// total is unchanged, every acknowledged commit is present, and every
// balance is exactly its value before the round plus the transfers whose
// transactions committed — so no transaction is partially present.

const (
	bankAccounts = 10
	bankInitial  = 1000
	bankDB       = 1
)

var bgCtx = context.Background()

// intent is a transfer attempted by the transaction xid.
type intent struct {
	from, to, amount int64
}

func openBank(t testing.TB, fsys vfs.FS, dir string, nbuffers int) (*txn.Manager, *table.Table) {
	t.Helper()
	m, err := txn.Open(fsys, dir, txn.Options{Engine: engineOptions(t, nbuffers)})
	if err != nil {
		t.Fatalf("open/recovery: %v", err)
	}
	rel, err := heap.OpenLogged(m.Engine(), relID, desc)
	must(t, err)
	return m, table.New(m, rel, bankDB, uint32(relID))
}

func bankIDIs(id int64) table.Pred {
	return func(r table.Row) (bool, error) { return r.Values[0].Int8() == id, nil }
}

// bankTransfer runs one transfer in tx, calling noteXID with the
// transaction's XID before anything is written.
func bankTransfer(tbl *table.Table, tx *txn.Txn, rng *rand.Rand, in intent, noteXID func(uint64)) error {
	xid, err := tx.AssignXID()
	if err != nil {
		return err
	}
	noteXID(xid)
	pad := func() string {
		n := rng.Intn(100)
		if rng.Intn(8) == 0 {
			n = 1500 + rng.Intn(2000) // cross-page updates
		}
		return padding(n, 'b')
	}
	add := func(d int64) func(table.Row) ([]types.Datum, error) {
		return func(r table.Row) ([]types.Datum, error) {
			return rowValues(r.Values[0].Int8(), r.Values[1].Int8()+d, pad()), nil
		}
	}
	if _, err := tbl.UpdateWhere(bgCtx, tx, bankIDIs(in.from), add(-in.amount)); err != nil {
		return err
	}
	_, err = tbl.UpdateWhere(bgCtx, tx, bankIDIs(in.to), add(in.amount))
	return err
}

// bankBalances reads all balances with a new transaction.
func bankBalances(tbl *table.Table, m *txn.Manager, iso txn.IsolationLevel) (map[int64]int64, error) {
	tx, err := m.Begin(iso)
	if err != nil {
		return nil, err
	}
	defer tx.Abort()
	rows, err := tbl.SelectWhere(bgCtx, tx, nil, false, table.WaitBlock)
	if err != nil {
		return nil, err
	}
	out := map[int64]int64{}
	for _, r := range rows {
		id := r.Values[0].Int8()
		if _, dup := out[id]; dup {
			return nil, fmt.Errorf("account %d visible twice", id)
		}
		out[id] = r.Values[1].Int8()
	}
	return out, nil
}

func checkTotal(bal map[int64]int64) error {
	var s int64
	for _, v := range bal {
		s += v
	}
	if len(bal) != bankAccounts || s != bankAccounts*bankInitial {
		return fmt.Errorf("%d accounts with total %d, want %d with total %d", len(bal), s, bankAccounts, bankAccounts*bankInitial)
	}
	return nil
}

// bankSetup inserts the accounts in one committed transaction.
func bankSetup(tbl *table.Table, m *txn.Manager) error {
	tx, err := m.Begin(txn.ReadCommitted)
	if err != nil {
		return err
	}
	rows := make([][]types.Datum, bankAccounts)
	for a := range rows {
		rows[a] = rowValues(int64(a), bankInitial, "")
	}
	if err := tbl.InsertRows(bgCtx, tx, rows...); err != nil {
		_ = tx.Abort()
		return err
	}
	return tx.Commit()
}

// TestBankCrash runs concurrent transfers (mixed isolation levels) on a
// MemFS, crashes at a random file operation (with torn writes; sometimes
// again during recovery), recovers and checks the invariants, for several
// rounds per seed.
func TestBankCrash(t *testing.T) {
	seeds, rounds, maxTx := 24, 3, 150
	if testing.Short() {
		seeds, rounds, maxTx = 4, 2, 60
	}
	for seed := range seeds {
		t.Run(fmt.Sprint(seed), func(t *testing.T) { runBankCrash(t, int64(seed), rounds, maxTx) })
	}
}

func runBankCrash(t *testing.T, seed int64, rounds, maxTx int) {
	const workers = 4
	rng := rand.New(rand.NewSource(seed))
	fsys := vfs.NewMem()
	{
		m, err := txn.Open(fsys, dataDir, txn.Options{Engine: engineOptions(t, 32)})
		must(t, err)
		_, err = heap.CreateLogged(m.Engine(), relID, desc)
		must(t, err)
		must(t, m.Close())
	}
	m, tbl := openBank(t, fsys, dataDir, 32)
	must(t, bankSetup(tbl, m))
	base, err := bankBalances(tbl, m, txn.ReadCommitted)
	must(t, err)
	must(t, checkTotal(base))
	var totalAcked, totalCommitted, totalAttempts, midCrashes int

	for round := 0; round < rounds; round++ {
		var (
			mu       sync.Mutex
			intents  = map[uint64]intent{} // every transaction that may write
			acked    = map[uint64]bool{}   // commits acknowledged to the "client"
			stop     atomic.Bool
			done     atomic.Int64
			fsOps    atomic.Int64
			minDone  = 5 + rng.Int63n(20)
			crashAt  = 1 + rng.Int63n(int64(maxTx)*workers*2)
			crashOpt = vfs.CrashOptions{Seed: rng.Int63(), TornWrites: true}
			snapMu   sync.Mutex
			snap     *vfs.MemFS
			ackedAt  map[uint64]bool
			present  map[uint64]intent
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
			// Every transaction that may have written to the image is
			// registered by now.
			mu.Lock()
			present = make(map[uint64]intent, len(intents))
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

		errc := make(chan error, workers+2)
		var wg sync.WaitGroup
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				wrng := rand.New(rand.NewSource(seed*1000 + int64(round*workers+w)))
				for i := 0; i < maxTx && !stop.Load(); i++ {
					in := intent{from: wrng.Int63n(bankAccounts), amount: 1 + wrng.Int63n(100)}
					in.to = (in.from + 1 + wrng.Int63n(bankAccounts-1)) % bankAccounts
					iso := []txn.IsolationLevel{txn.ReadCommitted, txn.RepeatableRead}[wrng.Intn(2)]
					for !stop.Load() {
						tx, err := m.Begin(iso)
						if err != nil {
							errc <- err
							return
						}
						err = bankTransfer(tbl, tx, wrng, in, func(xid uint64) {
							mu.Lock()
							intents[xid] = in
							mu.Unlock()
						})
						if err == nil && wrng.Intn(10) == 0 {
							if err := tx.Abort(); err != nil { // client-side rollback
								if !stop.Load() {
									errc <- err
								}
								return
							}
							done.Add(1)
							break
						}
						if err == nil {
							xid := tx.XID()
							if err = tx.Commit(); err == nil {
								mu.Lock()
								acked[xid] = true
								mu.Unlock()
								done.Add(1)
								break
							}
						}
						_ = tx.Abort()
						if !errs.IsRetryable(err) {
							if !stop.Load() {
								errc <- err
							}
							return
						}
					}
				}
			}()
		}
		bgDone := make(chan struct{})
		var bg sync.WaitGroup
		bg.Add(2)
		go func() { // checkpointer
			defer bg.Done()
			for !stop.Load() {
				select {
				case <-bgDone:
					return
				case <-time.After(time.Duration(rng.Intn(3000)) * time.Microsecond):
				}
				if err := m.Engine().Checkpoint(false); err != nil && !stop.Load() {
					errc <- err
					return
				}
			}
		}()
		go func() { // Repeatable Read reader: constant total in every snapshot
			defer bg.Done()
			for !stop.Load() {
				select {
				case <-bgDone:
					return
				case <-time.After(300 * time.Microsecond):
				}
				bal, err := bankBalances(tbl, m, txn.RepeatableRead)
				if err == nil {
					err = checkTotal(bal)
				}
				if err != nil && !stop.Load() {
					errc <- fmt.Errorf("reader: %w", err)
					return
				}
			}
		}()
		wg.Wait()
		close(bgDone)
		bg.Wait()
		takeSnapshot() // if the workload ended before crashAt
		fsys.SetFaultHook(nil)
		close(errc)
		for err := range errc {
			t.Fatalf("round %d: workload: %v", round, err)
		}

		// Recover from the crashed image; the old manager is abandoned.
		fsys = snap
		if rng.Intn(2) == 0 {
			fsys.SetFaultHook(vfs.FailAfter(rng.Intn(60), vfs.OpWrite, vfs.OpSync, vfs.OpSyncDir,
				vfs.OpRename, vfs.OpTruncate, vfs.OpRemove))
			if m2, err := txn.Open(fsys, dataDir, txn.Options{Engine: engineOptions(t, 32)}); err == nil {
				_ = m2 // abandoned
			}
			fsys.SetFaultHook(nil)
			fsys = fsys.Crash(vfs.CrashOptions{Seed: rng.Int63(), TornWrites: true})
		}
		m, tbl = openBank(t, fsys, dataDir, 32)
		if err := checkDiskPages(m.Engine().Smgr(), relID); err != nil {
			t.Fatalf("round %d: %v", round, err)
		}
		want := make(map[int64]int64, len(base))
		for a, v := range base {
			want[a] = v
		}
		committed := 0
		for x, in := range present {
			st, err := m.Status(x)
			must(t, err)
			switch st {
			case txn.XidInProgress:
				t.Fatalf("round %d: xid %d in progress after recovery", round, x)
			case txn.XidCommitted:
				want[in.from] -= in.amount
				want[in.to] += in.amount
				committed++
			default:
				if ackedAt[x] {
					t.Fatalf("round %d: acknowledged commit of xid %d lost", round, x)
				}
			}
		}
		got, err := bankBalances(tbl, m, txn.ReadCommitted)
		must(t, err)
		if err := checkTotal(got); err != nil {
			t.Fatalf("round %d: after recovery: %v", round, err)
		}
		for a, v := range want {
			if got[a] != v {
				t.Fatalf("round %d: account %d has %d, want %d from the committed transfers", round, a, got[a], v)
			}
		}
		base = got
		totalAcked += len(ackedAt)
		totalCommitted += committed
		totalAttempts += len(present)
	}
	must(t, m.Close())
	if totalAcked == 0 {
		t.Fatal("no transfer was acknowledged")
	}
	t.Logf("%d rounds (%d crashed amid the workload): %d transactions, %d committed after recovery, %d acknowledged",
		rounds, midCrashes, totalAttempts, totalCommitted, totalAcked)
}

// errBankChild reports a broken invariant inside the kill -9 child.
var errBankChild = errors.New("bank child invariant violated")

// Environment variable passed to the child process of TestKill9Bank.
const envBankChildDir = "S1MP0L_BANK_CHILD_DIR"

// TestKill9Bank is the "real kill -9" test of transactions. The child
// process (TestKill9BankChild) runs concurrent bank transfers on the OS
// file system and prints "I <xid> <from> <to> <amount>" before a
// transaction writes and "C <xid>" after its commit returned
// (acknowledged); it prints "S" once the accounts exist. The parent kills
// it with SIGKILL at a random time, recovers a copy of the data directory
// and checks: the accounts and their total are intact, every acknowledged
// commit is committed, and every balance equals the initial balance plus
// exactly the transfers whose transactions committed. The next iteration
// restarts the child on the crashed directory, so it recovers (and may be
// killed during recovery).
func TestKill9Bank(t *testing.T) {
	if testing.Short() {
		t.Skip("spawns processes; skipped in -short mode")
	}
	const iterations = 6
	dir := t.TempDir()
	rng := rand.New(rand.NewSource(time.Now().UnixNano()))
	st := &bankChildState{intents: map[uint64]intent{}, acked: map[uint64]bool{}}
	for iter := 0; iter < iterations; iter++ {
		d := time.Duration(200+rng.Intn(1000)) * time.Millisecond
		if err := runBankChild(dir, d, st); err != nil {
			t.Fatalf("iteration %d: %v", iter, err)
		}
		copyDir(t, dir, filepath.Join(t.TempDir(), "copy"), func(copyDir string) {
			verifyBank(t, copyDir, st)
		})
		t.Logf("iteration %d: %d transactions attempted, %d acknowledged commits so far", iter, len(st.intents), len(st.acked))
	}
	if len(st.acked) == 0 {
		t.Fatal("child never acknowledged a commit")
	}
}

type bankChildState struct {
	setup   bool // the child reported the accounts as created
	intents map[uint64]intent
	acked   map[uint64]bool
}

func runBankChild(dir string, d time.Duration, st *bankChildState) error {
	cmd := exec.Command(os.Args[0], "-test.run=^TestKill9BankChild$", "-test.count=1", "-test.timeout=60s")
	cmd.Env = append(os.Environ(), envBankChildDir+"="+dir)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	timer := time.AfterFunc(d, func() { _ = cmd.Process.Kill() }) // SIGKILL
	defer timer.Stop()
	br := bufio.NewReader(stdout)
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			break // EOF, or a partial line cut by the kill
		}
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		nums := make([]int64, len(f)-1)
		for i := range nums {
			if nums[i], err = strconv.ParseInt(f[i+1], 10, 64); err != nil {
				return fmt.Errorf("bad child line %q", line)
			}
		}
		switch {
		case f[0] == "S" && len(nums) == 0:
			st.setup = true
		case f[0] == "I" && len(nums) == 4:
			st.intents[uint64(nums[0])] = intent{from: nums[1], to: nums[2], amount: nums[3]}
		case f[0] == "C" && len(nums) == 1:
			if _, ok := st.intents[uint64(nums[0])]; !ok {
				return fmt.Errorf("commit of unknown xid %d", nums[0])
			}
			st.acked[uint64(nums[0])] = true
		}
	}
	err = cmd.Wait()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != -1 {
		return fmt.Errorf("child was not killed: %v\nstderr:\n%s", err, stderr.String())
	}
	return nil
}

func verifyBank(t *testing.T, dir string, st *bankChildState) {
	t.Helper()
	m, err := txn.Open(vfs.NewOS(), dir, txn.Options{Engine: engineOptions(t, 64)})
	if err != nil {
		t.Fatalf("recovery: %v", err)
	}
	defer m.Close()
	rel, err := heap.OpenLogged(m.Engine(), relID, desc)
	if errors.Is(err, fs.ErrNotExist) && !st.setup {
		return // killed before the table was created
	}
	must(t, err)
	if err := checkDiskPages(m.Engine().Smgr(), relID); err != nil {
		t.Fatal(err)
	}
	tbl := table.New(m, rel, bankDB, uint32(relID))
	got, err := bankBalances(tbl, m, txn.ReadCommitted)
	must(t, err)
	if len(got) == 0 && !st.setup {
		return // killed before the setup committed
	}
	if err := checkTotal(got); err != nil {
		t.Fatalf("after recovery: %v", err)
	}
	want := map[int64]int64{}
	for a := int64(0); a < bankAccounts; a++ {
		want[a] = bankInitial
	}
	for x, in := range st.intents {
		s, err := m.Status(x)
		must(t, err)
		switch s {
		case txn.XidCommitted:
			want[in.from] -= in.amount
			want[in.to] += in.amount
		case txn.XidInProgress:
			t.Fatalf("xid %d in progress after recovery", x)
		default:
			if st.acked[x] {
				t.Fatalf("acknowledged commit of xid %d lost", x)
			}
		}
	}
	for a, v := range want {
		if got[a] != v {
			t.Fatalf("account %d has %d, want %d from the committed transfers", a, got[a], v)
		}
	}
}

// TestKill9BankChild is the child process of TestKill9Bank; it does
// nothing unless started by it.
func TestKill9BankChild(t *testing.T) {
	dir := os.Getenv(envBankChildDir)
	if dir == "" {
		t.Skip("only run as the child of TestKill9Bank")
	}
	m, err := txn.Open(vfs.NewOS(), dir, txn.Options{Engine: engineOptions(t, 32)})
	must(t, err)
	if ok, err := m.Engine().Smgr().Exists(relID, smgr.MainFork); err != nil {
		t.Fatal(err)
	} else if !ok {
		_, err := heap.CreateLogged(m.Engine(), relID, desc)
		must(t, err)
	}
	rel, err := heap.OpenLogged(m.Engine(), relID, desc)
	must(t, err)
	tbl := table.New(m, rel, bankDB, uint32(relID))
	bal, err := bankBalances(tbl, m, txn.ReadCommitted)
	must(t, err)
	if len(bal) == 0 {
		must(t, bankSetup(tbl, m))
	} else if err := checkTotal(bal); err != nil {
		t.Fatalf("%v: %v", errBankChild, err)
	}

	var outMu sync.Mutex
	say := func(format string, args ...any) {
		outMu.Lock()
		defer outMu.Unlock()
		// Unbuffered: the line is in the pipe before the next step.
		if _, err := fmt.Fprintf(os.Stdout, format+"\n", args...); err != nil {
			panic(err)
		}
	}
	say("S")

	const workers = 4
	errc := make(chan error, workers+2)
	for w := 0; w < workers; w++ {
		go func() {
			rng := rand.New(rand.NewSource(time.Now().UnixNano() + int64(w)))
			for {
				in := intent{from: rng.Int63n(bankAccounts), amount: 1 + rng.Int63n(100)}
				in.to = (in.from + 1 + rng.Int63n(bankAccounts-1)) % bankAccounts
				iso := []txn.IsolationLevel{txn.ReadCommitted, txn.RepeatableRead}[rng.Intn(2)]
				for {
					tx, err := m.Begin(iso)
					if err != nil {
						errc <- err
						return
					}
					err = bankTransfer(tbl, tx, rng, in, func(xid uint64) {
						say("I %d %d %d %d", xid, in.from, in.to, in.amount)
					})
					if err == nil {
						xid := tx.XID()
						if err = tx.Commit(); err == nil {
							say("C %d", xid)
							break
						}
					}
					_ = tx.Abort()
					if !errs.IsRetryable(err) {
						errc <- err
						return
					}
				}
			}
		}()
	}
	go func() { // checkpointer
		for {
			time.Sleep(20 * time.Millisecond)
			if err := m.Engine().Checkpoint(false); err != nil {
				errc <- err
				return
			}
		}
	}()
	go func() { // Repeatable Read reader
		for {
			time.Sleep(5 * time.Millisecond)
			bal, err := bankBalances(tbl, m, txn.RepeatableRead)
			if err == nil {
				if err = checkTotal(bal); err != nil {
					err = fmt.Errorf("%w: %w", errBankChild, err)
				}
			}
			if err != nil {
				errc <- err
				return
			}
		}
	}()
	select {
	case err := <-errc:
		t.Fatalf("child workload: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("child was not killed")
	}
}
