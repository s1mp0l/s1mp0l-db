// Package catalog implements the system catalogs (PostgreSQL's catalog/
// directory, relcache and namespace lookup) and transactional DDL: CREATE
// TABLE and DROP TABLE with NOT NULL, CHECK, DEFAULT, PRIMARY KEY and
// UNIQUE, and CREATE INDEX / DROP INDEX (B+tree indexes, package btree).
// Open is the "open the database" entry point: it opens (or recovers) the
// cluster with txn.Open and bootstraps the catalogs on first use.
//
// # Catalogs
//
// The catalogs are ordinary WAL-logged heap relations with PostgreSQL's
// bootstrap OIDs, whose relation file id equals the OID, and they describe
// themselves: pg_class and pg_attribute hold rows for every catalog, so
// LookupTable("pg_class") + OpenTable work exactly as for user tables.
//
//	pg_namespace  (oid, nspname)                     2615: pg_catalog 11, public 2200
//	pg_class      (oid, relname, relnamespace, relkind, relfilenode, relnatts, relchecks)  1259
//	pg_attribute  (attrelid, attname, atttypid, attlen, attnum, atttypmod,
//	               attnotnull, atthasdef, attisdropped)                                    1249
//	pg_type       (oid, typname, typnamespace, typlen, typbyval, typtype, typcategory)     1247
//	pg_attrdef    (oid, adrelid, adnum, adbin)                                             2604
//	pg_constraint (oid, conname, connamespace, contype, conrelid, conindid, conkey, conbin) 2606
//	pg_index      (indexrelid, indrelid, indnatts, indisunique, indisprimary, indkey,
//	               indoption)                                                               2610
//	pg_database   (oid, datname)                                                           1262: postgres 5
//
// Column types are limited to those of package types: OIDs are int8,
// "char" and name columns are text, int2 is int4, conkey (int2[] in
// PostgreSQL) is its text form "{1,2}", indkey and indoption (int2vector)
// their text form "1 2" (indoption bits: 1 DESC, 2 NULLS FIRST). adbin and conbin hold the
// expression as SQL text (ast.String; PostgreSQL's pg_get_expr form) and
// are parsed back with parser.ParseExpr. pg_type has the types of package
// types with their real OIDs (bool 16, int8 20, int4 23, text 25, float8
// 701, varchar 1043, timestamp 1114). varchar(n) has atttypmod n (not
// n+4 as in PostgreSQL); see ResolveType. Tables have no row types in
// pg_type.
//
// # Bootstrap
//
// On a cluster without a complete catalog, Open creates the catalog files
// (WAL-logged creates) and inserts their rows with txn.BootstrapXID, which
// every snapshot sees as committed; the pg_database row comes last and
// marks completion (WAL is replayed in order, so if it survives a crash
// everything before it does). A partial catalog left by a crash during
// bootstrap is dropped and rebuilt after a checkpoint (so its WAL is never
// replayed again).
//
// # Lookups and locks
//
// Catalog reads use txn.Txn.CatalogSnapshot: a fresh MVCC snapshot per
// lookup, even in Repeatable Read (as PostgreSQL's catalog snapshot), with
// the transaction's own earlier commands visible. LookupTable resolves the
// name, takes the table lock (AccessShare by default, held to the end of
// the transaction) and resolves the name again; if a concurrent DROP or
// CREATE changed what it denotes while the lock was awaited, it starts
// over (PostgreSQL's RangeVarGetRelidExtended). Unqualified names search
// pg_catalog, then public. There is no descriptor cache: each lookup scans
// the catalogs (the catalogs themselves have no indexes), which is always consistent with
// concurrent DDL. Heap relation handles are cached per relation file and
// evicted when a DROP commits or a CREATE aborts.
//
// # DDL
//
// CreateTable allocates an OID (also the relation file id), locks it
// AccessExclusive, inserts the pg_class row after a uniqueness check by
// name, creates the file and inserts the pg_attribute, pg_attrdef and
// pg_constraint rows; DropTable locks the table AccessExclusive and
// deletes those rows. Both increment the command counter: the change is
// visible to the transaction's later commands at once, to others after
// commit, and undone by ROLLBACK (the rows are MVCC rows).
//
// Name uniqueness (no unique index yet): under a mutex, the pg_class rows
// with the name are checked with a dirty snapshot (txn.SatisfiesDirty) and
// the new row is inserted only if none is live; a row being inserted or
// deleted by a running transaction makes the creator wait for it (outside
// the mutex, through the lock manager, so deadlocks are detected) and
// check again. So a concurrent CREATE of the same name fails with 42P07
// after the first commits and succeeds if it aborts.
//
// # Indexes
//
// An index is a pg_class row (relkind 'i', in its table's namespace, so
// index and table names share the name check of CREATE TABLE) plus a
// pg_index row; its relation file id is its OID, like a table's. TableDesc
// lists a table's indexes (IndexDesc, ordered by OID) and OpenTable returns
// a table.Table that maintains them on INSERT and UPDATE (B+tree handles
// are cached per relation file). PRIMARY KEY and UNIQUE constraints get a
// unique index named after the constraint (pg_constraint.conindid), built
// by CreateTable; generated names follow PostgreSQL (<table>_pkey,
// <table>_<cols>_key, <table>_<cols>_idx, with 1, 2, ... appended while
// the name is taken). CreateIndex builds an index under a Share lock on
// the table (see there for which tuples are indexed and how CREATE UNIQUE
// INDEX checks existing rows), DropIndex takes AccessExclusive on the
// table, DropTable drops the table's indexes; files of created and dropped
// indexes are handled like those of tables (below). A relation name that
// denotes an index is rejected where a table is expected (42809).
// VerifyIndexes / VerifyTableIndexes are an amcheck-like consistency
// check of indexes against their tables.
//
// # Relation files, abort, commit and crashes
//
// Like PostgreSQL's pending deletes: CreateTable schedules the new file
// for unlinking at abort (txn.Txn.DropRelOnAbort), DropTable at commit
// (DropRelOnCommit). The transaction manager lists these relation file
// ids in the abort/commit record, and unlinks the files after the record
// (after the commit is durable), before releasing the transaction's
// locks. Redo of the commit/abort record unlinks them again and forgets
// missing pages of them, so recovery of WAL touching a dropped relation
// works and a committed DROP never leaves its file behind. A crash before
// the abort record (or between a commit and its unlink, if a checkpoint
// passed the commit record) leaves an orphaned file that no committed
// pg_class row references; Open removes those (KeepOrphans disables it).
// Since relation file ids are OIDs and OIDs are never reused, an orphan
// can never be mistaken for a live table.
package catalog
