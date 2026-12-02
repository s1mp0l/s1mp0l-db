package table

import (
	"fmt"
	"math/rand"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/s1mp0l/s1mp0l-db/internal/errs"
	"github.com/s1mp0l/s1mp0l-db/internal/txn"
)

// transfer moves amount from account a to b with two UPDATE statements
// (balance = balance -/+ amount) in transaction tx.
func transfer(tbl *Table, tx *txn.Txn, a, b, amount int64) error {
	if _, err := tbl.UpdateWhere(ctx, tx, idIs(a), addVal(-amount)); err != nil {
		return err
	}
	_, err := tbl.UpdateWhere(ctx, tx, idIs(b), addVal(amount))
	return err
}

// TestBankTransfer: concurrent transfers between accounts at every
// isolation level (and mixed), retried on 40001/40P01, while Repeatable
// Read readers check that every snapshot sees the same total and Read
// Committed readers that every single statement does. At the end every
// balance equals its initial value plus the committed transfers (no lost
// update) and the total is unchanged.
func TestBankTransfer(t *testing.T) {
	modes := []string{"READ COMMITTED", "REPEATABLE READ", "SERIALIZABLE", "mixed"}
	for i, mode := range modes {
		t.Run(mode, func(t *testing.T) {
			runBank(t, int64(i), func(rng *rand.Rand) txn.IsolationLevel {
				if i < 3 {
					return levels[i]
				}
				return levels[rng.Intn(3)]
			})
		})
	}
}

func runBank(t *testing.T, seed int64, iso func(*rand.Rand) txn.IsolationLevel) {
	const (
		accounts = 8
		initial  = 1000
	)
	workers, transfers := 8, 60
	if testing.Short() {
		workers, transfers = 6, 25
	}
	e := newEnv(t)
	init := map[int64]int64{}
	for a := int64(0); a < accounts; a++ {
		init[a] = initial
	}
	e.setup(t, init)

	var (
		mu       sync.Mutex
		net      = map[int64]int64{} // committed balance changes
		retries  atomic.Int64
		stop     atomic.Bool
		wg       sync.WaitGroup
		readers  sync.WaitGroup
		errc     = make(chan error, workers+4)
		nsnaps   atomic.Int64
		readSums = func(tx *txn.Txn) (int64, int, error) {
			rows, err := e.tbl.SelectWhere(ctx, tx, nil, false, WaitBlock)
			var s int64
			for _, r := range rows {
				s += r.Values[1].Int8()
			}
			return s, len(rows), err
		}
	)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rng := rand.New(rand.NewSource(seed*100 + int64(w)))
			for i := 0; i < transfers; i++ {
				a := rng.Int63n(accounts)
				b := (a + 1 + rng.Int63n(accounts-1)) % accounts
				amount := 1 + rng.Int63n(50)
				level := iso(rng)
				for {
					tx, err := e.m.Begin(level)
					if err != nil {
						errc <- err
						return
					}
					err = transfer(e.tbl, tx, a, b, amount)
					if err == nil {
						err = tx.Commit()
					}
					if err == nil {
						mu.Lock()
						net[a] -= amount
						net[b] += amount
						mu.Unlock()
						break
					}
					_ = tx.Abort()
					if !errs.IsRetryable(err) {
						errc <- fmt.Errorf("transfer %d->%d at %s: %w", a, b, level, err)
						return
					}
					retries.Add(1)
				}
			}
		}()
	}
	for r := 0; r < 2; r++ {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for !stop.Load() {
				level := txn.RepeatableRead
				if r == 1 {
					level = txn.ReadCommitted
				}
				tx, err := e.m.Begin(level)
				if err != nil {
					errc <- err
					return
				}
				// Several statements: in RR all see the same snapshot.
				for k := 0; k < 3; k++ {
					s, n, err := readSums(tx)
					if err != nil {
						errc <- err
						return
					}
					if s != accounts*initial || n != accounts {
						errc <- fmt.Errorf("%s reader saw total %d over %d accounts", level, s, n)
						return
					}
					nsnaps.Add(1)
				}
				if err := tx.Commit(); err != nil {
					errc <- err
					return
				}
				time.Sleep(200 * time.Microsecond)
			}
		}()
	}
	wg.Wait()
	stop.Store(true)
	readers.Wait()
	close(errc)
	for err := range errc {
		t.Fatal(err)
	}
	got := e.committedRead(t)
	var total int64
	for a := int64(0); a < accounts; a++ {
		if got[a] != initial+net[a] {
			t.Fatalf("account %d: balance %d, want %d (lost or phantom update)", a, got[a], initial+net[a])
		}
		total += got[a]
	}
	if total != accounts*initial {
		t.Fatalf("total %d", total)
	}
	t.Logf("%d transfers, %d retries, %d reader statements", workers*transfers, retries.Load(), nsnaps.Load())
}
