// Package crash holds the end-to-end crash tests of milestones M3 ("WAL &
// crash recovery") and M4 ("Transactions & MVCC"): a real heap (package
// heap) on a real xlog.Engine, crashed either deterministically with the
// fault-injecting vfs.MemFS (torn writes, crashes during recovery) or with
// SIGKILL of a child process working on the OS file system. The tests
// check that recovery always yields a state containing every acknowledged
// change and nothing torn; the bank-transfer tests (bank_test.go) run
// concurrent transactions through package access/table and check that
// the total balance is invariant and no transaction is partially present.
//
// The package lives outside heap and xlog because it needs both (heap
// imports xlog). It contains no non-test code.
package crash
