package catalog

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/s1mp0l/s1mp0l-db/internal/access/table"
	"github.com/s1mp0l/s1mp0l-db/internal/access/tuple"
	"github.com/s1mp0l/s1mp0l-db/internal/errs"
	"github.com/s1mp0l/s1mp0l-db/internal/lock"
	"github.com/s1mp0l/s1mp0l-db/internal/sql/ast"
	"github.com/s1mp0l/s1mp0l-db/internal/sql/parser"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/smgr"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/vfs"
	"github.com/s1mp0l/s1mp0l-db/internal/txn"
	"github.com/s1mp0l/s1mp0l-db/internal/types"
	"github.com/s1mp0l/s1mp0l-db/internal/wal"
	"github.com/s1mp0l/s1mp0l-db/internal/xlog"
)

const dir = "/db"

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func testOptions() Options {
	return Options{Txn: txn.Options{Engine: xlog.Options{NBuffers: 64, WAL: wal.Options{SegmentSize: 256 << 10}}}}
}

func openMem(t testing.TB, fsys vfs.FS) *Catalog {
	t.Helper()
	c, err := Open(fsys, dir, testOptions())
	must(t, err)
	return c
}

func begin(t testing.TB, c *Catalog, iso txn.IsolationLevel) *txn.Txn {
	t.Helper()
	tx, err := c.Begin(iso)
	must(t, err)
	return tx
}

// createSQL parses a CREATE TABLE statement and runs it.
func createSQL(c *Catalog, tx *txn.Txn, sql string) (*TableDesc, *Notice, error) {
	stmt, err := parser.Parse(sql)
	if err != nil {
		return nil, nil, err
	}
	spec, err := SpecFromAST(stmt.(*ast.CreateTableStmt))
	if err != nil {
		return nil, nil, err
	}
	return c.CreateTable(context.Background(), tx, spec)
}

func mustCreate(t testing.TB, c *Catalog, tx *txn.Txn, sql string) *TableDesc {
	t.Helper()
	d, n, err := createSQL(c, tx, sql)
	must(t, err)
	if n != nil || d == nil {
		t.Fatalf("%s: notice %v", sql, n)
	}
	return d
}

func wantCode(t testing.TB, err error, code errs.Code) {
	t.Helper()
	if err == nil {
		t.Fatalf("got no error, want SQLSTATE %s", code)
	}
	if got := errs.CodeOf(err); got != code {
		t.Fatalf("got SQLSTATE %s (%v), want %s", got, err, code)
	}
}

func scanAll(t testing.TB, tbl *table.Table, tx *txn.Txn) []table.Row {
	t.Helper()
	sc, err := tbl.Scan(context.Background(), tx, nil)
	must(t, err)
	var out []table.Row
	for {
		r, err := sc.Next()
		if errors.Is(err, io.EOF) {
			return out
		}
		must(t, err)
		out = append(out, r)
	}
}

func fileExists(t testing.TB, c *Catalog, rf smgr.RelFileID) bool {
	t.Helper()
	ok, err := c.e.Smgr().Exists(rf, smgr.MainFork)
	must(t, err)
	return ok
}

func TestBootstrapAndReopen(t *testing.T) {
	fsys := vfs.NewMem()
	c := openMem(t, fsys)
	ctx := context.Background()
	tx := begin(t, c, txn.ReadCommitted)
	all, err := c.ListTables(ctx, tx, true)
	must(t, err)
	var names []string
	for _, ti := range all {
		if ti.Schema != PgCatalogSchema {
			t.Fatalf("unexpected table %+v", ti)
		}
		names = append(names, ti.Name)
	}
	want := []string{"pg_attrdef", "pg_attribute", "pg_class", "pg_constraint", "pg_database", "pg_index", "pg_namespace", "pg_type"}
	if !slices.Equal(names, want) {
		t.Fatalf("catalogs %v, want %v", names, want)
	}
	user, err := c.ListTables(ctx, tx, false)
	must(t, err)
	if len(user) != 0 {
		t.Fatalf("user tables %v", user)
	}
	mustCreate(t, c, tx, "CREATE TABLE t (a int PRIMARY KEY, b varchar(10) NOT NULL DEFAULT 'x' || 'y', CHECK (a > 0))")
	must(t, tx.Commit())
	must(t, c.Close())

	// Reopen: no second bootstrap, the table survives.
	c = openMem(t, fsys)
	tx = begin(t, c, txn.ReadCommitted)
	d, err := c.LookupTable(ctx, tx, "", "t")
	must(t, err)
	if d.Schema != PublicSchema || len(d.Columns) != 2 || d.Columns[1].DefaultText != "('x' || 'y')" {
		t.Fatalf("desc %+v", d)
	}
	n := 0
	tbl, err := c.OpenTable(mustLookup(t, c, tx, "pg_class"))
	must(t, err)
	for _, r := range scanAll(t, tbl, tx) {
		if r.Values[relName].Text() == "pg_class" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("pg_class rows for pg_class after reopen: %d", n)
	}
	must(t, tx.Commit())
	must(t, c.Close())
}

func mustLookup(t testing.TB, c *Catalog, tx *txn.Txn, name string) *TableDesc {
	t.Helper()
	d, err := c.LookupTable(context.Background(), tx, "", name)
	must(t, err)
	return d
}

func TestSelfDescribing(t *testing.T) {
	c := openMem(t, vfs.NewMem())
	defer c.Close()
	tx := begin(t, c, txn.ReadCommitted)
	defer tx.Abort()
	for _, def := range catDefs {
		d := mustLookup(t, c, tx, def.name)
		if d.OID != def.oid || d.RelFileNode != smgr.RelFileID(def.oid) || d.Namespace != PgCatalogNamespace || !d.IsSystem() {
			t.Fatalf("%s: %+v", def.name, d)
		}
		if len(d.Columns) != len(def.cols) {
			t.Fatalf("%s: %d columns, want %d", def.name, len(d.Columns), len(def.cols))
		}
		for i, col := range d.Columns {
			if col.Name != def.cols[i].name || col.Type != def.cols[i].typ || col.Num != i+1 || col.NotNull != def.cols[i].notNull {
				t.Fatalf("%s column %d: %+v", def.name, i, col)
			}
		}
	}
	// SELECT * FROM pg_class sees pg_class, through the user-table path.
	tbl, err := c.OpenTable(mustLookup(t, c, tx, "pg_class"))
	must(t, err)
	found := false
	for _, r := range scanAll(t, tbl, tx) {
		if r.Values[relName].Text() == "pg_class" && datumOID(r.Values[relOID]) == PgClassOID {
			found = true
		}
	}
	if !found {
		t.Fatal("pg_class does not see itself")
	}
	// pg_type has the real OIDs.
	tbl, err = c.OpenTable(mustLookup(t, c, tx, "pg_type"))
	must(t, err)
	got := map[string]uint32{}
	for _, r := range scanAll(t, tbl, tx) {
		got[r.Values[1].Text()] = datumOID(r.Values[0])
	}
	want := map[string]uint32{"bool": 16, "int8": 20, "int4": 23, "text": 25, "float8": 701, "varchar": 1043, "timestamp": 1114}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("pg_type %s = %d, want %d (all: %v)", k, got[k], v, got)
		}
	}
	// Schema-qualified lookup.
	if _, err := c.LookupTable(context.Background(), tx, "pg_catalog", "pg_attribute"); err != nil {
		t.Fatal(err)
	}
}

func TestCreateLookupDrop(t *testing.T) {
	c := openMem(t, vfs.NewMem())
	defer c.Close()
	ctx := context.Background()
	tx := begin(t, c, txn.ReadCommitted)
	d := mustCreate(t, c, tx, `CREATE TABLE public.items (
		id bigint PRIMARY KEY,
		name varchar(20) NOT NULL CHECK (length(name) > 0),
		price float8 DEFAULT 1.5 CHECK (price >= 0),
		qty int DEFAULT 0,
		created timestamp,
		flag boolean NULL,
		note text,
		UNIQUE (name, qty),
		CONSTRAINT positive CHECK (qty >= 0 OR price > 0),
		CHECK (qty < 1000))`)
	if d.OID < FirstNormalOID || uint32(d.RelFileNode) != d.OID || !fileExists(t, c, d.RelFileNode) {
		t.Fatalf("desc %+v", d)
	}
	// Visible to the creating transaction's next command.
	got := mustLookup(t, c, tx, "items")
	if got.OID != d.OID || got.Schema != "public" {
		t.Fatalf("lookup %+v", got)
	}
	wantCols := []Column{
		{Name: "id", Num: 1, Type: types.Int8, Typmod: -1, NotNull: true},
		{Name: "name", Num: 2, Type: types.Varchar, Typmod: 20, NotNull: true},
		{Name: "price", Num: 3, Type: types.Float8, Typmod: -1, DefaultText: "1.5"},
		{Name: "qty", Num: 4, Type: types.Int4, Typmod: -1, DefaultText: "0"},
		{Name: "created", Num: 5, Type: types.Timestamp, Typmod: -1},
		{Name: "flag", Num: 6, Type: types.Bool, Typmod: -1},
		{Name: "note", Num: 7, Type: types.Text, Typmod: -1},
	}
	if len(got.Columns) != len(wantCols) {
		t.Fatalf("columns %+v", got.Columns)
	}
	for i, w := range wantCols {
		g := got.Columns[i]
		if g.Name != w.Name || g.Num != w.Num || g.Type != w.Type || g.Typmod != w.Typmod || g.NotNull != w.NotNull || g.DefaultText != w.DefaultText {
			t.Fatalf("column %d: got %+v, want %+v", i, g, w)
		}
		if (g.Default != nil) != (w.DefaultText != "") || g.Default != nil && ast.String(g.Default) != w.DefaultText {
			t.Fatalf("column %d default %v", i, g.Default)
		}
	}
	var cons []string
	for _, con := range got.Constraints {
		cons = append(cons, fmt.Sprintf("%s %s %v %s", con.Name, con.Type, con.Columns, con.Text))
	}
	wantCons := []string{
		"items_id_not_null n [1] ",
		"items_name_check c [] (length(name) > 0)",
		"items_name_not_null n [2] ",
		"items_name_qty_key u [2 4] ",
		"items_pkey p [1] ",
		"items_price_check c [] (price >= 0)",
		"items_qty_check c [] (qty < 1000)",
		"positive c [] ((qty >= 0) OR (price > 0))",
	}
	if !slices.Equal(cons, wantCons) {
		t.Fatalf("constraints\n%q\nwant\n%q", cons, wantCons)
	}
	if len(got.Checks) != 4 || got.Checks[0].Name != "items_name_check" || got.Checks[0].Expr == nil {
		t.Fatalf("checks %+v", got.Checks)
	}
	if pk := got.PrimaryKey(); !slices.Equal(pk, []int{1}) {
		t.Fatalf("pk %v", pk)
	}
	// Insert and read through the table layer.
	tbl, err := c.OpenTable(got)
	must(t, err)
	vals := []types.Datum{types.NewInt8(1), types.NewVarchar("a"), types.NewFloat8(2), types.NewInt4(3),
		types.NullOf(types.Timestamp), types.NewBool(true), types.NewText("n")}
	must(t, tbl.InsertRows(ctx, tx, vals))
	if rows := scanAll(t, tbl, tx); len(rows) != 1 {
		t.Fatalf("rows %v", rows)
	}
	must(t, tx.Commit())

	// Another transaction sees it; drop it.
	tx = begin(t, c, txn.RepeatableRead)
	list, err := c.ListTables(ctx, tx, false)
	must(t, err)
	if len(list) != 1 || list[0].Name != "items" || list[0].Schema != "public" {
		t.Fatalf("list %+v", list)
	}
	n, err := c.DropTable(ctx, tx, "", "items", false)
	must(t, err)
	if n != nil {
		t.Fatalf("notice %v", n)
	}
	_, err = c.LookupTable(ctx, tx, "", "items")
	wantCode(t, err, errs.UndefinedTable)
	must(t, tx.Abort())
	if !fileExists(t, c, d.RelFileNode) {
		t.Fatal("file of a table dropped by an aborted transaction is gone")
	}
	tx = begin(t, c, txn.ReadCommitted)
	_, err = c.DropTable(ctx, tx, "", "items", false)
	must(t, err)
	if !fileExists(t, c, d.RelFileNode) {
		t.Fatal("file unlinked before commit")
	}
	must(t, tx.Commit())
	if fileExists(t, c, d.RelFileNode) {
		t.Fatal("file of dropped table still exists after commit")
	}
	tx = begin(t, c, txn.ReadCommitted)
	_, err = c.LookupTable(ctx, tx, "", "items")
	wantCode(t, err, errs.UndefinedTable)
	must(t, tx.Abort())
	// No catalog rows remain for it.
	tx = begin(t, c, txn.ReadCommitted)
	snap, err := tx.CatalogSnapshot()
	must(t, err)
	for _, cat := range []struct {
		oid uint32
		col int
	}{{PgClassOID, relOID}, {PgAttributeOID, attRelID}, {PgAttrdefOID, adRelID}, {PgConstraintOID, conRelID}} {
		must(t, c.scan(cat.oid, snap, func(_ tuple.TID, v []types.Datum) error {
			if datumOID(v[cat.col]) == d.OID {
				return fmt.Errorf("catalog %d still has a row for the dropped table", cat.oid)
			}
			return nil
		}))
	}
	must(t, tx.Abort())
}

func TestDDLErrors(t *testing.T) {
	c := openMem(t, vfs.NewMem())
	defer c.Close()
	ctx := context.Background()
	setup := begin(t, c, txn.ReadCommitted)
	mustCreate(t, c, setup, "CREATE TABLE t (a int)")
	must(t, setup.Commit())

	cases := []struct {
		sql  string
		code errs.Code
	}{
		{"CREATE TABLE t (b int)", errs.DuplicateTable},
		{"CREATE TABLE u (a int, a text)", errs.DuplicateColumn},
		{"CREATE TABLE u (a nosuchtype)", errs.UndefinedObject},
		{"CREATE TABLE u (a int PRIMARY KEY, b int, PRIMARY KEY (b))", errs.InvalidTableDefinition},
		{"CREATE TABLE u (a int, PRIMARY KEY (z))", errs.UndefinedColumn},
		{"CREATE TABLE u (a int, UNIQUE (a, a))", errs.DuplicateColumn},
		{"CREATE TABLE u (a int CHECK (z > 0))", errs.UndefinedColumn},
		{"CREATE TABLE u (a int DEFAULT a + 1)", errs.InvalidColumnReference},
		{"CREATE TABLE u (a int CHECK (a IN (SELECT 1)))", errs.FeatureNotSupported},
		{"CREATE TABLE u (a int, CONSTRAINT x CHECK (a > 0), CONSTRAINT x CHECK (a < 9))", errs.DuplicateObject},
		{"CREATE TABLE u (a int NULL NOT NULL)", errs.SyntaxError},
		{"CREATE TABLE u (a int DEFAULT 1 DEFAULT 2)", errs.SyntaxError},
		{"CREATE TABLE u (a varchar(0))", errs.InvalidParameterValue},
		{"CREATE TABLE u (a int4(3))", errs.SyntaxError},
		{"CREATE TABLE u (a int[])", errs.FeatureNotSupported},
		{"CREATE TABLE nosuch.u (a int)", errs.InvalidSchemaName},
		{"CREATE TABLE pg_catalog.u (a int)", errs.InsufficientPrivilege},
	}
	for _, tc := range cases {
		tx := begin(t, c, txn.ReadCommitted)
		_, _, err := createSQL(c, tx, tc.sql)
		if err == nil {
			t.Fatalf("%s: no error", tc.sql)
		}
		if errs.CodeOf(err) != tc.code {
			t.Fatalf("%s: got %s (%v), want %s", tc.sql, errs.CodeOf(err), err, tc.code)
		}
		must(t, tx.Abort())
	}

	// A failed DDL statement aborts the transaction block.
	tx := begin(t, c, txn.ReadCommitted)
	_, _, err := createSQL(c, tx, "CREATE TABLE t (b int)")
	wantCode(t, err, errs.DuplicateTable)
	_, err = c.LookupTable(ctx, tx, "", "t")
	wantCode(t, err, errs.InFailedSQLTransaction)
	must(t, tx.Abort())

	// IF NOT EXISTS / IF EXISTS.
	tx = begin(t, c, txn.ReadCommitted)
	d, n, err := createSQL(c, tx, "CREATE TABLE IF NOT EXISTS t (b int)")
	must(t, err)
	if d != nil || n == nil || n.Code != errs.DuplicateTable || n.Message != `relation "t" already exists, skipping` {
		t.Fatalf("desc %v notice %v", d, n)
	}
	n, err = c.DropTable(ctx, tx, "", "nosuch", true)
	must(t, err)
	if n == nil || n.Message != `table "nosuch" does not exist, skipping` {
		t.Fatalf("notice %v", n)
	}
	_, err = c.DropTable(ctx, tx, "", "nosuch", false)
	wantCode(t, err, errs.UndefinedTable)
	must(t, tx.Abort())

	tx = begin(t, c, txn.ReadCommitted)
	_, err = c.DropTable(ctx, tx, "", "pg_class", false)
	wantCode(t, err, errs.InsufficientPrivilege)
	must(t, tx.Abort())

	tx = begin(t, c, txn.ReadCommitted)
	_, err = c.LookupTable(ctx, tx, "", "nosuch")
	wantCode(t, err, errs.UndefinedTable)
	must(t, tx.Abort())

	// No orphaned file from the failed creations.
	assertNoOrphans(t, c)
}

// assertNoOrphans checks that every user relation file belongs to a
// committed table and vice versa.
func assertNoOrphans(t testing.TB, c *Catalog) {
	t.Helper()
	tx := begin(t, c, txn.ReadCommitted)
	defer tx.Abort()
	list, err := c.ListTables(context.Background(), tx, false)
	must(t, err)
	want := map[smgr.RelFileID]bool{}
	for _, ti := range list {
		want[smgr.RelFileID(ti.OID)] = true
	}
	rels, err := c.e.Smgr().ListRels()
	must(t, err)
	for _, r := range rels {
		if uint32(r) >= FirstNormalOID && !want[r] {
			t.Fatalf("orphaned relation file %d", r)
		}
		delete(want, r)
	}
	if len(want) != 0 {
		t.Fatalf("tables without files: %v", want)
	}
}

func TestRollbackCreate(t *testing.T) {
	c := openMem(t, vfs.NewMem())
	defer c.Close()
	ctx := context.Background()
	tx := begin(t, c, txn.ReadCommitted)
	d := mustCreate(t, c, tx, "CREATE TABLE r (a int)")
	tbl, err := c.OpenTable(d)
	must(t, err)
	must(t, tbl.InsertRows(ctx, tx, []types.Datum{types.NewInt4(1)}))
	if !fileExists(t, c, d.RelFileNode) {
		t.Fatal("no file")
	}
	must(t, tx.Abort())
	if fileExists(t, c, d.RelFileNode) {
		t.Fatal("file of aborted CREATE still exists")
	}
	tx = begin(t, c, txn.ReadCommitted)
	_, err = c.LookupTable(ctx, tx, "", "r")
	wantCode(t, err, errs.UndefinedTable)
	must(t, tx.Abort())

	// Same name again; create + drop in one transaction, then commit.
	tx = begin(t, c, txn.ReadCommitted)
	d2 := mustCreate(t, c, tx, "CREATE TABLE r (a int)")
	_, err = c.DropTable(ctx, tx, "", "r", false)
	must(t, err)
	d3 := mustCreate(t, c, tx, "CREATE TABLE r (b text)")
	must(t, tx.Commit())
	if fileExists(t, c, d2.RelFileNode) || !fileExists(t, c, d3.RelFileNode) {
		t.Fatal("wrong files after create/drop/create")
	}
	tx = begin(t, c, txn.ReadCommitted)
	got := mustLookup(t, c, tx, "r")
	if got.OID != d3.OID || got.Columns[0].Name != "b" {
		t.Fatalf("got %+v", got)
	}
	must(t, tx.Commit())
	assertNoOrphans(t, c)
}

func TestRollbackDropKeepsData(t *testing.T) {
	c := openMem(t, vfs.NewMem())
	defer c.Close()
	ctx := context.Background()
	tx := begin(t, c, txn.ReadCommitted)
	d := mustCreate(t, c, tx, "CREATE TABLE k (a int)")
	tbl, err := c.OpenTable(d)
	must(t, err)
	for i := range 100 {
		must(t, tbl.InsertRows(ctx, tx, []types.Datum{types.NewInt4(int32(i))}))
	}
	must(t, tx.Commit())
	tx = begin(t, c, txn.ReadCommitted)
	_, err = c.DropTable(ctx, tx, "", "k", false)
	must(t, err)
	must(t, tx.Abort())
	tx = begin(t, c, txn.ReadCommitted)
	tbl, err = c.OpenTable(mustLookup(t, c, tx, "k"))
	must(t, err)
	if n := len(scanAll(t, tbl, tx)); n != 100 {
		t.Fatalf("%d rows after rolled-back DROP", n)
	}
	must(t, tx.Commit())
}

func TestDDLVisibility(t *testing.T) {
	c := openMem(t, vfs.NewMem())
	defer c.Close()
	ctx := context.Background()
	creator := begin(t, c, txn.ReadCommitted)
	rr := begin(t, c, txn.RepeatableRead)
	_, err := rr.Snapshot() // RR snapshot taken before the CREATE
	must(t, err)
	mustCreate(t, c, creator, "CREATE TABLE v (a int)")
	other := begin(t, c, txn.ReadCommitted)
	_, err = c.LookupTable(ctx, other, "", "v")
	wantCode(t, err, errs.UndefinedTable) // uncommitted: invisible
	must(t, other.Abort())
	list, err := c.ListTables(ctx, rr, false)
	must(t, err)
	if len(list) != 0 {
		t.Fatalf("uncommitted table listed: %v", list)
	}
	must(t, creator.Commit())
	// Catalog lookups use a fresh snapshot even in Repeatable Read (as in
	// PostgreSQL); the rows inserted later stay invisible to its snapshot.
	d, err := c.LookupTable(ctx, rr, "", "v")
	must(t, err)
	tbl, err := c.OpenTable(d)
	must(t, err)
	if n := len(scanAll(t, tbl, rr)); n != 0 {
		t.Fatalf("rows %d", n)
	}
	must(t, rr.Commit())
}

func TestConcurrentCreateSameName(t *testing.T) {
	for _, commitFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("commit=%v", commitFirst), func(t *testing.T) {
			c := openMem(t, vfs.NewMem())
			defer c.Close()
			t1 := begin(t, c, txn.ReadCommitted)
			mustCreate(t, c, t1, "CREATE TABLE s (a int)")
			t2 := begin(t, c, txn.RepeatableRead)
			_, err := t2.Snapshot()
			must(t, err)
			done := make(chan error, 1)
			go func() {
				_, _, err := createSQL(c, t2, "CREATE TABLE s (b int)")
				done <- err
			}()
			waitBlocked(t, c, t2, done)
			if commitFirst {
				must(t, t1.Commit())
				wantCode(t, <-done, errs.DuplicateTable)
				must(t, t2.Abort())
			} else {
				must(t, t1.Abort())
				must(t, <-done)
				must(t, t2.Commit())
			}
			tx := begin(t, c, txn.ReadCommitted)
			d := mustLookup(t, c, tx, "s")
			want := "a"
			if !commitFirst {
				want = "b"
			}
			if d.Columns[0].Name != want {
				t.Fatalf("columns %+v", d.Columns)
			}
			must(t, tx.Commit())
			assertNoOrphans(t, c)
		})
	}
}

func TestConcurrentCreateStress(t *testing.T) {
	c := openMem(t, vfs.NewMem())
	defer c.Close()
	const workers, names = 8, 4
	var wg sync.WaitGroup
	var mu sync.Mutex
	created := map[string]int{}
	for w := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 10 {
				name := fmt.Sprintf("x%d", (w+i)%names)
				tx, err := c.Begin(txn.ReadCommitted)
				if err != nil {
					t.Error(err)
					return
				}
				_, _, err = createSQL(c, tx, "CREATE TABLE "+name+" (a int)")
				if err != nil {
					if !errs.Is(err, errs.DuplicateTable) && !errs.IsRetryable(err) {
						t.Error(err)
					}
					_ = tx.Abort()
					continue
				}
				if i%3 == 0 {
					_ = tx.Abort()
					continue
				}
				if err := tx.Commit(); err != nil {
					t.Error(err)
					return
				}
				mu.Lock()
				created[name]++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	for name, n := range created {
		if n != 1 {
			t.Fatalf("%s created %d times", name, n)
		}
	}
	tx := begin(t, c, txn.ReadCommitted)
	list, err := c.ListTables(context.Background(), tx, false)
	must(t, err)
	must(t, tx.Commit())
	if len(list) != len(created) {
		t.Fatalf("listed %v, created %v", list, created)
	}
	assertNoOrphans(t, c)
}

func TestDropWaitsForReaders(t *testing.T) {
	c := openMem(t, vfs.NewMem())
	defer c.Close()
	ctx := context.Background()
	tx := begin(t, c, txn.ReadCommitted)
	mustCreate(t, c, tx, "CREATE TABLE w (a int)")
	must(t, tx.Commit())

	reader := begin(t, c, txn.ReadCommitted)
	d := mustLookup(t, c, reader, "w") // AccessShare until the end
	dropper := begin(t, c, txn.ReadCommitted)
	done := make(chan error, 1)
	go func() {
		_, err := c.DropTable(ctx, dropper, "", "w", false)
		done <- err
	}()
	waitBlocked(t, c, dropper, done)
	tbl, err := c.OpenTable(d)
	must(t, err)
	scanAll(t, tbl, reader)
	must(t, reader.Commit())
	must(t, <-done)

	// A lookup now waits for the dropper and then fails.
	looker := begin(t, c, txn.ReadCommitted)
	lk := make(chan error, 1)
	go func() {
		_, err := c.LookupTable(ctx, looker, "", "w")
		lk <- err
	}()
	waitBlocked(t, c, looker, lk)
	must(t, dropper.Commit())
	wantCode(t, <-lk, errs.UndefinedTable)
	must(t, looker.Abort())

	// Two concurrent drops: the second fails after the first commits.
	tx = begin(t, c, txn.ReadCommitted)
	mustCreate(t, c, tx, "CREATE TABLE w (a int)")
	must(t, tx.Commit())
	d1 := begin(t, c, txn.ReadCommitted)
	_, err = c.DropTable(ctx, d1, "", "w", false)
	must(t, err)
	d2 := begin(t, c, txn.ReadCommitted)
	go func() {
		_, err := c.DropTable(ctx, d2, "", "w", false)
		done <- err
	}()
	waitBlocked(t, c, d2, done)
	must(t, d1.Commit())
	wantCode(t, <-done, errs.UndefinedTable)
	must(t, d2.Abort())
}

func TestOrphanCleanup(t *testing.T) {
	fsys := vfs.NewMem()
	c := openMem(t, fsys)
	tx := begin(t, c, txn.ReadCommitted)
	d := mustCreate(t, c, tx, "CREATE TABLE o (a int)")
	keep := begin(t, c, txn.ReadCommitted)
	k := mustCreate(t, c, keep, "CREATE TABLE kept (a int)")
	must(t, keep.Commit())
	// Simulate a crash before the abort record: power loss now.
	crashed := fsys.Crash(vfs.CrashOptions{Seed: 1})
	_ = tx
	c2 := openMem(t, crashed)
	defer c2.Close()
	if fileExists(t, c2, d.RelFileNode) {
		t.Fatal("orphaned file of the crashed CREATE survived Open")
	}
	if !fileExists(t, c2, k.RelFileNode) {
		t.Fatal("committed table's file removed")
	}
	assertNoOrphans(t, c2)
}

func TestResolveType(t *testing.T) {
	cases := []struct {
		src    string
		id     types.ID
		typmod int32
		code   errs.Code
	}{
		{"int", types.Int4, -1, ""},
		{"integer", types.Int4, -1, ""},
		{"bigint", types.Int8, -1, ""},
		{"boolean", types.Bool, -1, ""},
		{"double precision", types.Float8, -1, ""},
		{"text", types.Text, -1, ""},
		{"varchar", types.Varchar, -1, ""},
		{"character varying(7)", types.Varchar, 7, ""},
		{"timestamp", types.Timestamp, -1, ""},
		{"pg_catalog.int8", types.Int8, -1, ""},
		{"timestamp(3)", 0, 0, errs.FeatureNotSupported},
		{"varchar(10485761)", 0, 0, errs.InvalidParameterValue},
		{"numeric", 0, 0, errs.UndefinedObject},
		{"foo.int4", 0, 0, errs.UndefinedObject},
	}
	for _, tc := range cases {
		tn, err := parser.ParseTypeName(tc.src)
		must(t, err)
		id, typmod, err := ResolveType(tn)
		if tc.code != "" {
			if errs.CodeOf(err) != tc.code {
				t.Fatalf("%s: got %v, want %s", tc.src, err, tc.code)
			}
			continue
		}
		must(t, err)
		if id != tc.id || typmod != tc.typmod {
			t.Fatalf("%s: got %d/%d", tc.src, id, typmod)
		}
	}
	if TypeName(types.Varchar) != "varchar" || TypeName(types.Invalid) != "" {
		t.Fatal("TypeName")
	}
}

func TestMakeObjectName(t *testing.T) {
	long := "abcdefghijklmnopqrstuvwxyzabcdefghijklmnopqrstuvwxyzabcdefghijklmnop"
	n := makeObjectName(long, "col", "check")
	if len(n) != NameMaxLen || n[len(n)-10:] != "_col_check" {
		t.Fatalf("%q", n)
	}
	if got := makeObjectName("t", "", "pkey"); got != "t_pkey" {
		t.Fatal(got)
	}
}

func TestGeneratedNamesUniqueInNamespace(t *testing.T) {
	c := openMem(t, vfs.NewMem())
	defer c.Close()
	tx := begin(t, c, txn.ReadCommitted)
	mustCreate(t, c, tx, "CREATE TABLE g (a int CHECK (a > 0), CHECK (a < 10))")
	d := mustLookup(t, c, tx, "g")
	if d.Checks[0].Name != "g_a_check" || d.Checks[1].Name != "g_a_check1" {
		t.Fatalf("checks %+v", d.Checks)
	}
	must(t, tx.Commit())
}

// waitBlocked waits until tx is waiting for a lock (polling the lock
// manager's wait-for graph); it fails if done delivers first (the
// operation finished without waiting).
func waitBlocked(t testing.TB, c *Catalog, tx *txn.Txn, done <-chan error) {
	t.Helper()
	locks := c.Manager().Locks().(*lock.Manager)
	deadline := time.Now().Add(30 * time.Second)
	for len(locks.WaitsFor(tx.Owner())) == 0 {
		select {
		case err := <-done:
			t.Fatalf("finished without waiting: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("transaction did not block:\n%s", locks.Dump())
		}
		time.Sleep(time.Millisecond)
	}
}
