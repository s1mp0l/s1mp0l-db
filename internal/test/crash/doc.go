// Package crash holds the end-to-end crash tests of milestones M3 ("WAL &
// crash recovery") and M4 ("Transactions & MVCC"): a real heap (package
// heap) on a real xlog.Engine, crashed either deterministically with the
// fault-injecting vfs.MemFS (torn writes, crashes during recovery) or with
// SIGKILL of a child process working on the OS file system. The tests
// check that recovery always yields a state containing every acknowledged
// change and nothing torn; the bank-transfer tests (bank_test.go) run
// concurrent transactions through package access/table and check that
// the total balance is invariant and no transaction is partially present.
// The catalog tests (catalog_test.go, milestone M5) run concurrent CREATE
// TABLE / INSERT / DROP TABLE transactions through package catalog and
// crash during them and during bootstrap; after recovery the catalog
// matches exactly the committed DDL and data, and the relation files match
// the catalog (no orphans, no table without its file).
// The index crash test (index_test.go, milestone M7) runs concurrent SQL
// sessions on tables with primary keys, unique and secondary indexes,
// including CREATE / DROP INDEX, and checks after recovery that every
// index is consistent with its table (catalog.VerifyIndexes) and that
// the rows match the acknowledged commits; the catalog and SQL crash
// tests run the index verifier as well.
//
// The package lives outside heap and xlog because it needs both (heap
// imports xlog). It contains no non-test code.
package crash
