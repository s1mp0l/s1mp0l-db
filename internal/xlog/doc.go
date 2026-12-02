// Package xlog turns the write-ahead log of package wal into a durability
// and recovery mechanism: it owns the control file, WAL insertion with
// full-page images, checkpoints, and startup/crash recovery. It is the
// counterpart of PostgreSQL's xlog.c, xloginsert.c and xlogutils.c, and is
// generic over resource managers (heap, btree, ...), which plug in their
// redo routines through a Registry.
//
// # Data directory
//
//	dir/s1mp0l_control   control file (package control)
//	dir/wal/             WAL segments (package wal)
//	dir/base/            relation files (package smgr)
//
// # Logging a change
//
// A page modification follows PostgreSQL's protocol:
//
//	buf.Lock(buffer.LockExclusive)
//	... modify buf.Page() ...
//	end, err := e.Insert(rec, []*buffer.Buffer{buf}) // rec.Blocks[0] = buf's page
//	xlog.MarkModified(end, buf)                       // page LSN = end, dirty
//	buf.UnlockRelease()
//
// Insert attaches a full-page image (FPI) to every block whose page LSN is
// at or below the redo pointer of the latest checkpoint, i.e. on the first
// change of the page after the checkpoint started. The buffer pool flushes
// the WAL up to a page's LSN before writing the page (WAL before data).
//
// # Why full-page images make torn pages harmless
//
// Recovery replays from the redo pointer R of the last completed
// checkpoint C. A page write that was not followed by an fsync before C
// completed (and so may be torn) wrote a page containing a change after
// R: pages holding only older changes were written and fsynced by C's
// FlushAll before C's checkpoint record and control file update. The
// first change of that page after R carries an FPI and replay starts at
// R, so replay restores the page from the image before applying any later
// record to it, and never interprets the torn bytes.
//
// The FPI decision and the WAL insertion happen under a shared insert lock
// that the checkpointer takes exclusively to choose R (= the WAL insert
// position). Hence a record placed after R was always checked against R or
// a later redo pointer; without this a record could land after R without
// the image R requires.
//
// Two refinements complete the argument:
//
//   - Page initialization (WillInit / InitBufferForRedo, PostgreSQL's
//     REGBUF_WILL_INIT): a record that rebuilds a page from scratch (e.g.
//     the first insert into a new heap page) needs no image. Redo zeroes
//     the page without reading it — creating or extending the file as
//     needed — and re-applies it and every later change, all of which are
//     in the log, so whatever was torn on disk is irrelevant.
//
//   - Hint bits (PostgreSQL's wal_log_hints): a page dirtied only by
//     buffer.Buffer.MarkDirtyHint gets no record of its own, so without
//     help a torn write of it after a checkpoint could never be repaired.
//     The engine installs buffer.Options.HintWAL: the first hint change of
//     a page whose LSN is at or below the redo pointer logs an InfoFPI
//     record of the page and stamps the page with its LSN. The check and
//     the dirtying happen under the insert lock (shared), so a checkpoint
//     either moved the redo pointer before (and the image is taken) or
//     sees the page dirty in its FlushAll (and makes it durable).
//
// # Relation files
//
// CreateRelFork creates a relation fork and logs an RMSmgr InfoSmgrCreate
// record (PostgreSQL's XLOG_SMGR_CREATE); its redo creates the fork if it
// is missing. RMXLog and RMSmgr are built into every Registry.
//
// # Redo
//
// A resource manager's Redo uses RedoContext.ReadBufferForRedo for each
// block reference: an image is restored (stamped with the record's end
// LSN); otherwise, if the page LSN is at or past the record's end, the
// change is already there and is skipped — this makes replay idempotent,
// so a crash during recovery is harmless — else the RM applies it and
// calls FinishRedo. Page LSNs are END LSNs of records (package wal).
//
// # Checkpoints and the control file
//
// See Engine.Checkpoint for the steps. The control file (package control)
// is replaced atomically and is the commit point of a checkpoint: until it
// is durable, recovery still uses the previous checkpoint, whose WAL is
// only removed afterwards.
//
// # Startup
//
// Open reads the control file (bootstrapping a new cluster with an initial
// shutdown checkpoint if it does not exist). It then:
//
//  1. reads the checkpoint record the control file points to and checks
//     that it is a checkpoint with the same redo pointer and system id —
//     a missing or invalid checkpoint fails loudly (ErrBadCheckpoint);
//  2. opens the WAL for writing with wal.OpenAt(checkpoint LSN), which
//     finds the end of the valid log, cuts off any torn tail and fsyncs
//     the rest — so everything that will be replayed is durable before a
//     replayed page can be written;
//  3. if the cluster was shut down cleanly (state ShutDown, a shutdown
//     checkpoint, and no WAL after it) nothing is replayed;
//  4. otherwise it sets the state to InCrashRecovery, replays every record
//     from the redo pointer to the end of the log through the registry
//     (RMXLog records are handled internally), tracking the next XID/OID
//     (from checkpoint records and record XIDs), and takes an
//     end-of-recovery checkpoint;
//  5. the state becomes InProduction.
//
// A crash at any point during startup leaves the control file pointing to
// a valid checkpoint (the old one, or the end-of-recovery one), so the
// next startup simply recovers again.
package xlog
