package crash

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/s1mp0l/s1mp0l-db/internal/access/heap"
	"github.com/s1mp0l/s1mp0l-db/internal/access/tuple"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/smgr"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/vfs"
	"github.com/s1mp0l/s1mp0l-db/internal/xlog"
)

// Environment variables passed to the child process of TestKill9.
const (
	envChildDir  = "S1MP0L_CRASH_CHILD_DIR"
	envChildIter = "S1MP0L_CRASH_CHILD_ITER"
)

// TestKill9 is the "real kill -9" crash test. It re-executes the test
// binary as a child process running TestKill9Child, a concurrent heap
// workload on the OS file system that prints "A <id> <val>" for every row
// version whose WAL it has flushed (acknowledged). The parent kills the
// child with SIGKILL at a random time, then recovers a copy of the data
// directory in-process and checks that every acknowledged row exists with
// at least the acknowledged value and that all pages are intact. The next
// iteration restarts the child on the crashed directory itself, so the
// child performs crash recovery (and may be killed during it).
func TestKill9(t *testing.T) {
	if testing.Short() {
		t.Skip("spawns processes; skipped in -short mode")
	}
	const iterations = 6
	dir := t.TempDir()
	rng := rand.New(rand.NewSource(time.Now().UnixNano()))
	acked := map[int64]int64{} // row id -> highest acknowledged value
	for iter := 0; iter < iterations; iter++ {
		n, err := runChild(t, dir, iter, time.Duration(100+rng.Intn(900))*time.Millisecond, acked)
		if err != nil {
			t.Fatalf("iteration %d: %v", iter, err)
		}
		copyDir(t, dir, filepath.Join(t.TempDir(), "copy"), func(copyDir string) {
			verifyAcked(t, copyDir, acked)
		})
		t.Logf("iteration %d: %d new acknowledgements, %d acknowledged rows in total", iter, n, len(acked))
	}
	if len(acked) == 0 {
		t.Fatal("child never acknowledged anything")
	}
}

// runChild starts the child workload on dir, kills it after d and records
// its acknowledgements in acked. It returns the number of new ones.
func runChild(t *testing.T, dir string, iter int, d time.Duration, acked map[int64]int64) (int, error) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestKill9Child$", "-test.count=1", "-test.timeout=60s")
	cmd.Env = append(os.Environ(), envChildDir+"="+dir, envChildIter+"="+strconv.Itoa(iter))
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return 0, err
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	timer := time.AfterFunc(d, func() { _ = cmd.Process.Kill() }) // SIGKILL
	defer timer.Stop()
	n := 0
	br := bufio.NewReader(stdout)
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			// EOF, or a partial line cut by the kill: not acknowledged.
			break
		}
		f := strings.Fields(line)
		if len(f) != 3 || f[0] != "A" {
			continue // test framework output
		}
		id, err1 := strconv.ParseInt(f[1], 10, 64)
		val, err2 := strconv.ParseInt(f[2], 10, 64)
		if err1 != nil || err2 != nil {
			return n, fmt.Errorf("bad child line %q", line)
		}
		if old, ok := acked[id]; !ok || val > old {
			acked[id] = val
		}
		n++
	}
	err = cmd.Wait()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != -1 {
		// Not killed by a signal: the child failed (or finished, which it
		// must not before the kill).
		return n, fmt.Errorf("child was not killed: %v\nstderr:\n%s", err, stderr.String())
	}
	return n, nil
}

// verifyAcked recovers the cluster in dir and checks the acknowledged rows.
func verifyAcked(t *testing.T, dir string, acked map[int64]int64) {
	t.Helper()
	e, err := xlog.Open(vfs.NewOS(), dir, engineOptions(t, 64))
	if err != nil {
		t.Fatalf("recovery: %v", err)
	}
	defer e.Close()
	r, err := heap.OpenLogged(e, relID, desc)
	if errors.Is(err, fs.ErrNotExist) && len(acked) == 0 {
		return // killed before the relation was created
	}
	must(t, err)
	m, err := readState(r, e.Smgr())
	if err != nil {
		t.Fatalf("after recovery: %v", err)
	}
	rows, err := liveRows(m)
	if err != nil {
		t.Fatal(err)
	}
	for id, val := range acked {
		got, ok := rows[id]
		if !ok {
			t.Fatalf("acknowledged row %d missing after recovery", id)
		}
		if got < val {
			t.Fatalf("row %d: recovered value %d < acknowledged %d", id, got, val)
		}
	}
}

// copyDir copies the directory tree src to dst and calls f(dst).
func copyDir(t *testing.T, src, dst string, f func(string)) {
	t.Helper()
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		in, err := os.Open(p)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.Create(target)
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, in); err != nil {
			out.Close()
			return err
		}
		return out.Close()
	})
	must(t, err)
	f(dst)
}

// TestKill9Child is the child process of TestKill9; it does nothing unless
// started by it. It opens (recovering if needed) the cluster, creates the
// relation if needed, and runs inserts and updates from several goroutines
// with periodic checkpoints until it is killed. After each WAL flush it
// prints the acknowledged row versions.
func TestKill9Child(t *testing.T) {
	dir := os.Getenv(envChildDir)
	if dir == "" {
		t.Skip("only run as the child of TestKill9")
	}
	iter, err := strconv.Atoi(os.Getenv(envChildIter))
	must(t, err)
	e, err := xlog.Open(vfs.NewOS(), dir, engineOptions(t, 32))
	must(t, err)
	if ok, err := e.Smgr().Exists(relID, smgr.MainFork); err != nil {
		t.Fatal(err)
	} else if !ok {
		_, err := heap.CreateLogged(e, relID, desc)
		must(t, err)
	}

	var outMu sync.Mutex
	out := bufio.NewWriter(os.Stdout)
	const workers = 3
	var xidMu sync.Mutex
	nextXID := e.RecoveredNextXID()
	errc := make(chan error, workers+1)
	for w := 0; w < workers; w++ {
		go func() {
			errc <- childWorker(e, iter, w, &outMu, out, func() uint64 {
				xidMu.Lock()
				defer xidMu.Unlock()
				nextXID++
				return nextXID
			})
		}()
	}
	go func() {
		for {
			time.Sleep(20 * time.Millisecond)
			if err := e.Checkpoint(false); err != nil {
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

func childWorker(e *xlog.Engine, iter, w int, outMu *sync.Mutex, out *bufio.Writer, xid func() uint64) error {
	r, err := heap.OpenLogged(e, relID, desc)
	if err != nil {
		return err
	}
	rng := rand.New(rand.NewSource(int64(iter*100 + w)))
	// Ids are unique across iterations and workers.
	nextID := int64(iter)*1_000_000_000 + int64(w)*10_000_000
	type rowRef struct {
		id, val int64
		tid     tuple.TID
	}
	var mine []rowRef
	var pending []rowRef // changed since the last flush
	for {
		if len(mine) == 0 || rng.Intn(3) != 0 {
			ref := rowRef{id: nextID, val: 0}
			nextID++
			ref.tid, err = r.Insert(rowValues(ref.id, ref.val, padding(rng.Intn(300), 'k')), xid(), 0)
			if err != nil {
				return err
			}
			mine = append(mine, ref)
			pending = append(pending, ref)
		} else {
			i := rng.Intn(len(mine))
			ref := mine[i]
			ref.val++
			ref.tid, err = r.Update(mine[i].tid, rowValues(ref.id, ref.val, padding(rng.Intn(2000), 'u')), xid(), 0)
			if err != nil {
				return err
			}
			mine[i] = ref
			pending = append(pending, ref)
		}
		if rng.Intn(5) == 0 {
			// Every change made by this goroutine so far is before the
			// current insert position.
			if err := e.Flush(e.Log().InsertLSN()); err != nil {
				return err
			}
			outMu.Lock()
			for _, p := range pending {
				fmt.Fprintf(out, "A %d %d\n", p.id, p.val)
			}
			err := out.Flush()
			outMu.Unlock()
			if err != nil {
				return err
			}
			pending = pending[:0]
		}
	}
}
