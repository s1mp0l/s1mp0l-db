// Package crash holds the end-to-end crash tests of milestone M3 ("WAL &
// crash recovery"): a real heap (package heap) on a real xlog.Engine,
// crashed either deterministically with the fault-injecting vfs.MemFS
// (torn writes, crashes during recovery) or with SIGKILL of a child process
// working on the OS file system. The tests check that recovery always
// yields a state containing every acknowledged change and nothing torn.
//
// The package lives outside heap and xlog because it needs both (heap
// imports xlog). It contains no non-test code.
package crash
