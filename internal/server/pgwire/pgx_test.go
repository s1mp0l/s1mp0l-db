package pgwire_test

import (
	"context"
	"fmt"
	"math"
	"math/rand"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgconn/ctxwatch"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/s1mp0l/s1mp0l-db/internal/server/pgwire"
)

func TestConnectParameters(t *testing.T) {
	ts := startServer(t, pgwire.Config{})
	c := ts.connect("application_name=myapp")
	pc := c.PgConn()
	want := map[string]string{
		"server_version":              "16.0 (s1mp0l)",
		"server_encoding":             "UTF8",
		"client_encoding":             "UTF8",
		"DateStyle":                   "ISO, MDY",
		"integer_datetimes":           "on",
		"standard_conforming_strings": "on",
		"TimeZone":                    "UTC",
		"IntervalStyle":               "postgres",
		"is_superuser":                "on",
		"application_name":            "myapp",
		"session_authorization":       "tester",
	}
	for k, v := range want {
		if got := pc.ParameterStatus(k); got != v {
			t.Errorf("ParameterStatus(%s) = %q, want %q", k, got, v)
		}
	}
	if pc.PID() == 0 {
		t.Error("no BackendKeyData")
	}
	ctx := context.Background()
	// Changing a reported setting sends a new ParameterStatus.
	if _, err := c.Exec(ctx, "SET application_name = 'other'"); err != nil {
		t.Fatal(err)
	}
	if got := pc.ParameterStatus("application_name"); got != "other" {
		t.Errorf("application_name after SET = %q", got)
	}
	// RESET restores the startup value.
	if _, err := c.Exec(ctx, "RESET application_name"); err != nil {
		t.Fatal(err)
	}
	if got := pc.ParameterStatus("application_name"); got != "myapp" {
		t.Errorf("application_name after RESET = %q", got)
	}
	// options=-c ...
	c2 := ts.connect("options='-c statement_timeout=1234 -c default_transaction_isolation=repeatable\\ read'")
	var v string
	if err := c2.QueryRow(ctx, "SHOW statement_timeout").Scan(&v); err != nil || v != "1234" {
		t.Errorf("statement_timeout = %q, %v", v, err)
	}
	if err := c2.QueryRow(ctx, "SHOW transaction_isolation").Scan(&v); err != nil || v != "repeatable read" {
		t.Errorf("transaction_isolation = %q, %v", v, err)
	}
}

func TestStartupErrors(t *testing.T) {
	ts := startServer(t, pgwire.Config{MaxConnections: 2, Database: "s1mp0l"})
	ctx := context.Background()
	connErr := func(extra string) error {
		c, err := pgx.Connect(ctx, ts.connString(extra))
		if err == nil {
			c.Close(ctx)
		}
		return err
	}
	pe := wantCode(t, connErr("database=nope"), "3D000")
	if pe.Severity != "FATAL" || pe.Message != `database "nope" does not exist` {
		t.Errorf("error %+v", pe)
	}
	if err := connErr("database=s1mp0l"); err != nil {
		t.Errorf("alias database: %v", err)
	}
	wantCode(t, connErr("nosuchsetting=1"), "42704")
	wantCode(t, connErr("server_version=1"), "55P02")
	wantCode(t, connErr("options='-c statement_timeout=abc'"), "22023")

	// The third session exceeds MaxConnections.
	ts.connect("")
	ts.connect("")
	wantCode(t, connErr(""), "53300")
}

func TestAuthentication(t *testing.T) {
	users := map[string]string{"tester": "secret"}
	for _, m := range []pgwire.AuthMethod{pgwire.AuthPassword, pgwire.AuthMD5, pgwire.AuthSCRAM} {
		t.Run(string(m), func(t *testing.T) {
			ts := startServer(t, pgwire.Config{Auth: m, Users: users})
			ctx := context.Background()
			c, err := pgx.Connect(ctx, ts.connString("password=secret"))
			if err != nil {
				t.Fatal(err)
			}
			var n int
			if err := c.QueryRow(ctx, "SELECT 1").Scan(&n); err != nil || n != 1 {
				t.Fatal(n, err)
			}
			c.Close(ctx)
			_, err = pgx.Connect(ctx, ts.connString("password=wrong"))
			wantCode(t, err, "28P01")
			_, err = pgx.Connect(ctx, strings.Replace(ts.connString("password=secret"), "user=tester", "user=other", 1))
			wantCode(t, err, "28P01")
		})
	}
}

func TestDDLAndDML(t *testing.T) {
	ts := startServer(t, pgwire.Config{})
	ctx := context.Background()
	for i, mode := range allModes {
		t.Run(mode.String(), func(t *testing.T) {
			c := ts.connect("", mode)
			tbl := fmt.Sprintf("items%d", i)
			tag, err := c.Exec(ctx, "CREATE TABLE "+tbl+" (id int NOT NULL, name varchar(20), price float8 DEFAULT 1.5, CHECK (price >= 0))")
			if err != nil || tag.String() != "CREATE TABLE" {
				t.Fatal(tag, err)
			}
			for j := 1; j <= 5; j++ {
				tag, err = c.Exec(ctx, "INSERT INTO "+tbl+" (id, name, price) VALUES ($1, $2, $3)", j, fmt.Sprintf("item %d", j), float64(j)*2.5)
				if err != nil || tag.String() != "INSERT 0 1" {
					t.Fatal(tag, err)
				}
			}
			tag, err = c.Exec(ctx, "UPDATE "+tbl+" SET price = price + $1 WHERE id > $2", 1.0, 3)
			if err != nil || tag.String() != "UPDATE 2" || tag.RowsAffected() != 2 {
				t.Fatal(tag, err)
			}
			tag, err = c.Exec(ctx, "DELETE FROM "+tbl+" WHERE id = $1", 1)
			if err != nil || tag.String() != "DELETE 1" {
				t.Fatal(tag, err)
			}
			rows, err := c.Query(ctx, "SELECT id, name, price FROM "+tbl+" WHERE price > $1 ORDER BY id", 0.0)
			if err != nil {
				t.Fatal(err)
			}
			type item struct {
				ID    int32
				Name  string
				Price float64
			}
			items, err := pgx.CollectRows(rows, pgx.RowToStructByPos[item])
			if err != nil {
				t.Fatal(err)
			}
			want := []item{{2, "item 2", 5}, {3, "item 3", 7.5}, {4, "item 4", 11}, {5, "item 5", 13.5}}
			if fmt.Sprint(items) != fmt.Sprint(want) {
				t.Fatalf("got %v want %v", items, want)
			}
			fds := rows.FieldDescriptions()
			if len(fds) != 3 || fds[0].Name != "id" || fds[0].DataTypeOID != pgtype.Int4OID || fds[0].TableOID == 0 ||
				fds[0].TableAttributeNumber != 1 || fds[1].DataTypeOID != pgtype.VarcharOID || fds[1].TypeModifier != 24 ||
				fds[2].DataTypeOID != pgtype.Float8OID || fds[2].DataTypeSize != 8 {
				t.Errorf("field descriptions %+v", fds)
			}
			// RETURNING
			var id int64
			var name string
			if err := c.QueryRow(ctx, "INSERT INTO "+tbl+" (id, name) VALUES ($1, $2) RETURNING id, upper(name)", 10, "ten").Scan(&id, &name); err != nil || id != 10 || name != "TEN" {
				t.Fatal(id, name, err)
			}
			if _, err := c.Exec(ctx, "DROP TABLE "+tbl); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestParamAndResultTypes(t *testing.T) {
	ts := startServer(t, pgwire.Config{})
	ctx := context.Background()
	setup := ts.connect("")
	if _, err := setup.Exec(ctx, `CREATE TABLE types (i4 int, i8 bigint, f8 float8, b bool, t text, v varchar(10), ts timestamp)`); err != nil {
		t.Fatal(err)
	}
	stamp := time.Date(2024, 2, 29, 13, 14, 15, 123456000, time.UTC)
	for _, mode := range allModes {
		t.Run(mode.String(), func(t *testing.T) {
			c := ts.connect("", mode)
			if _, err := c.Exec(ctx, "DELETE FROM types"); err != nil {
				t.Fatal(err)
			}
			_, err := c.Exec(ctx, "INSERT INTO types VALUES ($1, $2, $3, $4, $5, $6, $7)",
				int32(-2147483648), int64(math.MaxInt64), -1.25e-300, true, "héllo 'quoted'", "short", stamp)
			if err != nil {
				t.Fatal(err)
			}
			_, err = c.Exec(ctx, "INSERT INTO types VALUES ($1, $2, $3, $4, $5, $6, $7)", nil, nil, nil, nil, nil, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			var (
				i4 *int32
				i8 *int64
				f8 *float64
				b  *bool
				s  *string
				v  *string
				tm *time.Time
			)
			rows, err := c.Query(ctx, "SELECT i4, i8, f8, b, t, v, ts FROM types ORDER BY i4 NULLS LAST")
			if err != nil {
				t.Fatal(err)
			}
			var n int
			for rows.Next() {
				if err := rows.Scan(&i4, &i8, &f8, &b, &s, &v, &tm); err != nil {
					t.Fatal(err)
				}
				if n == 0 {
					if *i4 != -2147483648 || *i8 != math.MaxInt64 || *f8 != -1.25e-300 || !*b || *s != "héllo 'quoted'" || *v != "short" || !tm.Equal(stamp) {
						t.Errorf("row 0: %v %v %v %v %q %q %v", *i4, *i8, *f8, *b, *s, *v, *tm)
					}
				} else if i4 != nil || i8 != nil || f8 != nil || b != nil || s != nil || v != nil || tm != nil {
					t.Errorf("row 1 not all NULL")
				}
				n++
			}
			if err := rows.Err(); err != nil || n != 2 {
				t.Fatal(n, err)
			}
			// Parameters typed by context; values of the wrong type fail.
			var sum int64
			if err := c.QueryRow(ctx, "SELECT i8 - $1 FROM types WHERE b = $2", 7, true).Scan(&sum); err != nil || sum != math.MaxInt64-7 {
				t.Fatal(sum, err)
			}
			var str string
			if err := c.QueryRow(ctx, "SELECT $1::text || $2", "a", "b").Scan(&str); err != nil || str != "ab" {
				t.Fatal(str, err)
			}
			_, err = c.Exec(ctx, "INSERT INTO types (v) VALUES ($1)", "much too long for ten")
			wantCode(t, err, "22001")
		})
	}
}

func TestBinaryAndTextFormats(t *testing.T) {
	ts := startServer(t, pgwire.Config{})
	ctx := context.Background()
	c := ts.connect("")
	pc := c.PgConn()
	sql := "SELECT $1::int, $2::bigint, $3::float8, $4::bool, $5::text, $6::timestamp"
	oids := []uint32{pgtype.Int4OID, pgtype.Int8OID, pgtype.Float8OID, pgtype.BoolOID, pgtype.TextOID, pgtype.TimestampOID}
	binParams := [][]byte{
		{0xff, 0xff, 0xff, 0xfe},       // -2
		{0, 0, 0, 1, 0, 0, 0, 0},       // 1<<32
		{0x3f, 0xf8, 0, 0, 0, 0, 0, 0}, // 1.5
		{1},                            // true
		[]byte("txt"),                  // text
		{0, 0, 0, 0, 0, 0, 0, 0x01},    // 2000-01-01 00:00:00.000001
	}
	textParams := [][]byte{[]byte("-2"), []byte("4294967296"), []byte("1.5"), []byte("t"), []byte("txt"), []byte("2000-01-01 00:00:00.000001")}
	wantText := []string{"-2", "4294967296", "1.5", "t", "txt", "2000-01-01 00:00:00.000001"}
	for _, pf := range []int16{0, 1} {
		for _, rf := range []int16{0, 1} {
			params := textParams
			if pf == 1 {
				params = binParams
			}
			res := pc.ExecParams(ctx, sql, params, oids, []int16{pf}, []int16{rf}).Read()
			if res.Err != nil {
				t.Fatalf("pf %d rf %d: %v", pf, rf, res.Err)
			}
			row := res.Rows[0]
			for i, v := range row {
				if rf == 0 && string(v) != wantText[i] {
					t.Errorf("text result %d = %q, want %q", i, v, wantText[i])
				}
				if rf == 1 && pf == 1 && string(v) != string(binParams[i]) {
					t.Errorf("binary result %d = %x, want %x", i, v, binParams[i])
				}
			}
		}
	}
	// Wrong binary length.
	res := pc.ExecParams(ctx, "SELECT $1::int", [][]byte{{1, 2, 3}}, []uint32{pgtype.Int4OID}, []int16{1}, nil).Read()
	wantCode(t, res.Err, "22P03")
	// Invalid text input.
	res = pc.ExecParams(ctx, "SELECT $1::int", [][]byte{[]byte("abc")}, []uint32{pgtype.Int4OID}, nil, nil).Read()
	wantCode(t, res.Err, "22P02")
	// smallint parameters are accepted as integer.
	res = pc.ExecParams(ctx, "SELECT $1 + 1", [][]byte{{0, 7}}, []uint32{pgtype.Int2OID}, []int16{1}, nil).Read()
	if res.Err != nil || string(res.Rows[0][0]) != "8" {
		t.Fatal(res.Err)
	}
}

func TestErrors(t *testing.T) {
	ts := startServer(t, pgwire.Config{})
	ctx := context.Background()
	for _, mode := range []pgx.QueryExecMode{pgx.QueryExecModeCacheStatement, pgx.QueryExecModeSimpleProtocol} {
		c := ts.connect("", mode)
		_, err := c.Exec(ctx, "SELECT 1 FROM WHERE", 1)
		if mode == pgx.QueryExecModeSimpleProtocol {
			_, err = c.Exec(ctx, "SELECT 1 FROM WHERE")
		}
		pe := wantCode(t, err, "42601")
		if pe.Position != 15 || pe.Message != `syntax error at or near "WHERE"` || pe.Severity != "ERROR" || pe.SeverityUnlocalized != "ERROR" {
			t.Errorf("%+v", pe)
		}
		_, err = c.Exec(ctx, "SELECT * FROM nope")
		wantCode(t, err, "42P01")
		_, err = c.Exec(ctx, "CREATE TABLE IF NOT EXISTS chk (a int CHECK (a > 0))")
		if err != nil {
			t.Fatal(err)
		}
		_, err = c.Exec(ctx, "INSERT INTO chk VALUES ($1)", -1)
		pe = wantCode(t, err, "23514")
		if pe.Detail != "Failing row contains (-1)." {
			t.Errorf("detail %q", pe.Detail)
		}
		var n int
		err = c.QueryRow(ctx, "SELECT 1 / $1::int", 0).Scan(&n)
		wantCode(t, err, "22012")
		// The connection is usable after errors.
		if err := c.QueryRow(ctx, "SELECT 2").Scan(&n); err != nil || n != 2 {
			t.Fatal(n, err)
		}
	}
}

func TestTransactions(t *testing.T) {
	ts := startServer(t, pgwire.Config{})
	ctx := context.Background()
	c := ts.connect("")
	if _, err := c.Exec(ctx, "CREATE TABLE acct (id int, bal int)"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Exec(ctx, "INSERT INTO acct VALUES (1, 100), (2, 100)"); err != nil {
		t.Fatal(err)
	}
	count := func(c *pgx.Conn) int {
		rows, _ := c.Query(ctx, "SELECT id FROM acct")
		ids, err := pgx.CollectRows(rows, pgx.RowTo[int32])
		if err != nil {
			t.Fatal(err)
		}
		return len(ids)
	}

	// Rollback.
	tx, err := c.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, "INSERT INTO acct VALUES ($1, $2)", 3, 0); err != nil {
		t.Fatal(err)
	}
	if c.PgConn().TxStatus() != 'T' {
		t.Errorf("tx status %c", c.PgConn().TxStatus())
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if n := count(c); n != 2 {
		t.Fatalf("%d rows after rollback", n)
	}

	// Commit, and an error inside the transaction.
	err = pgx.BeginFunc(ctx, c, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, "INSERT INTO acct VALUES ($1, $2)", 3, 0)
		return err
	})
	if err != nil || count(c) != 3 {
		t.Fatal(err)
	}
	tx, _ = c.Begin(ctx)
	_, err = tx.Exec(ctx, "SELECT 1/0")
	wantCode(t, err, "22012")
	if c.PgConn().TxStatus() != 'E' {
		t.Errorf("tx status %c", c.PgConn().TxStatus())
	}
	_, err = tx.Exec(ctx, "SELECT 1")
	wantCode(t, err, "25P02")
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}

	// Isolation levels: a Repeatable Read transaction keeps its snapshot
	// and fails to update a row changed concurrently.
	other := ts.connect("")
	for _, iso := range []pgx.TxIsoLevel{pgx.ReadCommitted, pgx.RepeatableRead, pgx.Serializable} {
		tx, err := c.BeginTx(ctx, pgx.TxOptions{IsoLevel: iso})
		if err != nil {
			t.Fatal(err)
		}
		var lvl string
		if err := tx.QueryRow(ctx, "SHOW transaction_isolation").Scan(&lvl); err != nil || lvl != string(iso) {
			t.Fatalf("level %q, want %q (%v)", lvl, iso, err)
		}
		var bal int
		if err := tx.QueryRow(ctx, "SELECT bal FROM acct WHERE id = 1").Scan(&bal); err != nil {
			t.Fatal(err)
		}
		if _, err := other.Exec(ctx, "UPDATE acct SET bal = bal + 1 WHERE id = $1", 1); err != nil {
			t.Fatal(err)
		}
		var bal2 int
		if err := tx.QueryRow(ctx, "SELECT bal FROM acct WHERE id = 1").Scan(&bal2); err != nil {
			t.Fatal(err)
		}
		_, err = tx.Exec(ctx, "UPDATE acct SET bal = bal - 1 WHERE id = $1", 1)
		if iso == pgx.ReadCommitted {
			if bal2 != bal+1 || err != nil {
				t.Errorf("read committed: %d -> %d, %v", bal, bal2, err)
			}
		} else {
			if bal2 != bal {
				t.Errorf("%s: snapshot changed %d -> %d", iso, bal, bal2)
			}
			wantCode(t, err, "40001")
		}
		_ = tx.Rollback(ctx)
	}

	// Read-only transactions.
	tx, err = c.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		t.Fatal(err)
	}
	_, err = tx.Exec(ctx, "DELETE FROM acct")
	wantCode(t, err, "25006")
	_ = tx.Rollback(ctx)
}

func TestBatchImplicitTransaction(t *testing.T) {
	ts := startServer(t, pgwire.Config{})
	ctx := context.Background()
	for i, mode := range allModes {
		c := ts.connect("", mode)
		tbl := fmt.Sprintf("b%d", i)
		if _, err := c.Exec(ctx, "CREATE TABLE "+tbl+" (a int)"); err != nil {
			t.Fatal(err)
		}
		// A batch runs in one implicit transaction: an error rolls back
		// the statements before it.
		b := &pgx.Batch{}
		b.Queue("INSERT INTO "+tbl+" VALUES ($1)", 1)
		b.Queue("INSERT INTO "+tbl+" VALUES ($1)", 2)
		b.Queue("SELECT 1 / $1::int", 0)
		b.Queue("INSERT INTO "+tbl+" VALUES ($1)", 3)
		err := c.SendBatch(ctx, b).Close()
		wantCode(t, err, "22012")
		var n int
		rows, _ := c.Query(ctx, "SELECT a FROM "+tbl)
		vals, err := pgx.CollectRows(rows, pgx.RowTo[int32])
		if err != nil || len(vals) != 0 {
			t.Fatalf("%s: rows %v after failed batch (%v)", mode, vals, err)
		}
		b = &pgx.Batch{}
		for j := 0; j < 10; j++ {
			b.Queue("INSERT INTO "+tbl+" VALUES ($1)", j)
		}
		b.Queue("SELECT a FROM " + tbl + " ORDER BY a DESC LIMIT 1")
		br := c.SendBatch(ctx, b)
		for j := 0; j < 10; j++ {
			if _, err := br.Exec(); err != nil {
				t.Fatal(err)
			}
		}
		if err := br.QueryRow().Scan(&n); err != nil || n != 9 {
			t.Fatal(n, err)
		}
		if err := br.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPreparedStatements(t *testing.T) {
	ts := startServer(t, pgwire.Config{})
	ctx := context.Background()
	c := ts.connect("")
	if _, err := c.Exec(ctx, "CREATE TABLE p (a int, b text)"); err != nil {
		t.Fatal(err)
	}
	sd, err := c.Prepare(ctx, "ins", "INSERT INTO p VALUES ($1, $2)")
	if err != nil {
		t.Fatal(err)
	}
	if len(sd.ParamOIDs) != 2 || sd.ParamOIDs[0] != pgtype.Int4OID || sd.ParamOIDs[1] != pgtype.TextOID || len(sd.Fields) != 0 {
		t.Fatalf("description %+v", sd)
	}
	for i := 0; i < 50; i++ {
		if _, err := c.Exec(ctx, "ins", i, fmt.Sprint(i)); err != nil {
			t.Fatal(err)
		}
	}
	// The statement cache reuses server-side statements; many distinct
	// statements make pgx evict and Close them.
	for i := 0; i < 600; i++ {
		var n int32
		if err := c.QueryRow(ctx, fmt.Sprintf("SELECT a + %d FROM p WHERE a = $1", i), int32(i%50)).Scan(&n); err != nil || int(n) != i%50+i {
			t.Fatal(n, err)
		}
	}
	if err := c.Deallocate(ctx, "ins"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Prepare(ctx, "ins", "INSERT INTO p VALUES ($1, $2)"); err != nil {
		t.Fatal(err)
	}
	if err := c.DeallocateAll(ctx); err != nil {
		t.Fatal(err)
	}
	_, err = c.PgConn().Prepare(ctx, "x", "SELECT $1 = a AND $1 = b FROM p", nil)
	wantCode(t, err, "42P08")
	_, err = c.Exec(ctx, "DEALLOCATE nope")
	wantCode(t, err, "26000")
	_, err = c.Exec(ctx, "DISCARD ALL")
	if err != nil {
		t.Fatal(err)
	}
	// A cached statement whose result type changes fails with 0A000, and
	// pgx recovers by preparing it again.
	q := "SELECT * FROM p WHERE $1::int IS NOT NULL"
	if _, err := c.Exec(ctx, q, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Exec(ctx, "DROP TABLE p; CREATE TABLE p (a text)"); err != nil {
		t.Fatal(err)
	}
	rows, _ := c.Query(ctx, q, 1)
	rows.Close()
	wantCode(t, rows.Err(), "0A000")
	if _, err := c.Exec(ctx, q, 1); err != nil {
		t.Fatal(err)
	}
}

func TestNotices(t *testing.T) {
	ts := startServer(t, pgwire.Config{})
	ctx := context.Background()
	var mu sync.Mutex
	var notices []*pgconn.Notice
	cfg, err := pgx.ParseConfig(ts.connString(""))
	if err != nil {
		t.Fatal(err)
	}
	cfg.OnNotice = func(_ *pgconn.PgConn, n *pgconn.Notice) {
		mu.Lock()
		notices = append(notices, n)
		mu.Unlock()
	}
	c, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	if _, err := c.Exec(ctx, "DROP TABLE IF EXISTS nothing"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Exec(ctx, "COMMIT"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Exec(ctx, "SET client_min_messages = warning; DROP TABLE IF EXISTS nothing"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(notices) != 2 {
		t.Fatalf("notices %+v", notices)
	}
	if n := notices[0]; n.Severity != "NOTICE" || n.Code != "00000" || n.Message != `table "nothing" does not exist, skipping` {
		t.Errorf("notice %+v", n)
	}
	if n := notices[1]; n.Severity != "WARNING" || n.Code != "25P01" || n.Message != "there is no transaction in progress" {
		t.Errorf("warning %+v", n)
	}
}

func TestLargeResult(t *testing.T) {
	ts := startServer(t, pgwire.Config{})
	ctx := context.Background()
	c := ts.connect("")
	if _, err := c.Exec(ctx, "CREATE TABLE big (n bigint, pad text); INSERT INTO big VALUES (0, 'xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx')"); err != nil {
		t.Fatal(err)
	}
	rowsWanted := 1 << 15
	if testing.Short() {
		rowsWanted = 1 << 12
	}
	for k := 1; k < rowsWanted; k *= 2 {
		if _, err := c.Exec(ctx, "INSERT INTO big SELECT n + $1, pad FROM big", k); err != nil {
			t.Fatal(err)
		}
	}
	for _, mode := range []pgx.QueryExecMode{pgx.QueryExecModeCacheStatement, pgx.QueryExecModeSimpleProtocol} {
		rows, err := c.Query(ctx, "SELECT n, pad FROM big", mode)
		if err != nil {
			t.Fatal(err)
		}
		var count, sum int64
		for rows.Next() {
			var n int64
			var pad string
			if err := rows.Scan(&n, &pad); err != nil {
				t.Fatal(err)
			}
			count++
			sum += n
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		r := int64(rowsWanted)
		if count != r || sum != r*(r-1)/2 {
			t.Fatalf("%s: count %d sum %d", mode, count, sum)
		}
	}
}

func TestConcurrentBankTransfers(t *testing.T) {
	ts := startServer(t, pgwire.Config{})
	ctx := context.Background()
	const accounts, initial = 10, 1000
	setup := ts.connect("")
	if _, err := setup.Exec(ctx, "CREATE TABLE bank (id int, bal bigint)"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < accounts; i++ {
		if _, err := setup.Exec(ctx, "INSERT INTO bank VALUES ($1, $2)", i, initial); err != nil {
			t.Fatal(err)
		}
	}
	workers, transfers := 6, 40
	if testing.Short() {
		transfers = 15
	}
	var retries atomic.Int64
	var wg sync.WaitGroup
	errc := make(chan error, workers)
	for w := 0; w < workers; w++ {
		mode := allModes[w%len(allModes)]
		c := ts.connect("", mode)
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			rng := rand.New(rand.NewSource(int64(w)))
			for i := 0; i < transfers; i++ {
				from, to := rng.Intn(accounts), rng.Intn(accounts)
				amount := rng.Intn(50) + 1
				for {
					err := pgx.BeginFunc(ctx, c, func(tx pgx.Tx) error {
						if _, err := tx.Exec(ctx, "UPDATE bank SET bal = bal - $1 WHERE id = $2", amount, from); err != nil {
							return err
						}
						_, err := tx.Exec(ctx, "UPDATE bank SET bal = bal + $1 WHERE id = $2", amount, to)
						return err
					})
					if pe := pgErr(err); pe != nil && (pe.Code == "40P01" || pe.Code == "40001") {
						retries.Add(1)
						continue
					}
					if err != nil {
						errc <- err
						return
					}
					break
				}
			}
		}(w)
	}
	wg.Wait()
	close(errc)
	for err := range errc {
		t.Fatal(err)
	}
	rows, _ := setup.Query(ctx, "SELECT bal FROM bank")
	bals, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		t.Fatal(err)
	}
	var total int64
	for _, b := range bals {
		total += b
	}
	if total != accounts*initial {
		t.Fatalf("total %d, want %d", total, accounts*initial)
	}
	t.Logf("%d retries after deadlocks", retries.Load())
}

func TestDeadlockSurfaced(t *testing.T) {
	ts := startServer(t, pgwire.Config{})
	ctx := context.Background()
	a, b := ts.connect(""), ts.connect("")
	if _, err := a.Exec(ctx, "CREATE TABLE dl (id int, v int); INSERT INTO dl VALUES (1, 0), (2, 0)"); err != nil {
		t.Fatal(err)
	}
	txA, _ := a.Begin(ctx)
	txB, _ := b.Begin(ctx)
	if _, err := txA.Exec(ctx, "UPDATE dl SET v = 1 WHERE id = 1"); err != nil {
		t.Fatal(err)
	}
	if _, err := txB.Exec(ctx, "UPDATE dl SET v = 2 WHERE id = 2"); err != nil {
		t.Fatal(err)
	}
	errA := make(chan error, 1)
	go func() {
		_, err := txA.Exec(ctx, "UPDATE dl SET v = 1 WHERE id = 2")
		errA <- err
	}()
	ts.waitLockWaiters(1) // A waits for the row lock of B
	_, errB := txB.Exec(ctx, "UPDATE dl SET v = 2 WHERE id = 1")
	ea := <-errA
	// Exactly one of them is the deadlock victim.
	if (pgErr(ea) != nil && pgErr(ea).Code == "40P01") == (pgErr(errB) != nil && pgErr(errB).Code == "40P01") {
		t.Fatalf("errors %v / %v", ea, errB)
	}
	_ = txA.Rollback(ctx)
	_ = txB.Rollback(ctx)
}

func TestCancel(t *testing.T) {
	ts := startServer(t, pgwire.Config{})
	ctx := context.Background()
	holder := ts.connect("")
	if _, err := holder.Exec(ctx, "CREATE TABLE lk (id int); INSERT INTO lk VALUES (1)"); err != nil {
		t.Fatal(err)
	}
	cfg, err := pgx.ParseConfig(ts.connString(""))
	if err != nil {
		t.Fatal(err)
	}
	cfg.BuildContextWatcherHandler = func(pc *pgconn.PgConn) ctxwatch.Handler {
		return &pgconn.CancelRequestContextWatcherHandler{Conn: pc, DeadlineDelay: 10 * time.Second}
	}
	waiter, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer waiter.Close(ctx)

	tx, err := holder.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, "UPDATE lk SET id = 2"); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []pgx.QueryExecMode{pgx.QueryExecModeSimpleProtocol, pgx.QueryExecModeCacheStatement} {
		// Cancel once the UPDATE is really waiting for the row lock (a
		// fixed deadline could fire before the statement reached the
		// server, and the cancel request would find nothing to cancel).
		cctx, cancel := context.WithCancel(ctx)
		errc := make(chan error, 1)
		go func() {
			_, err := waiter.Exec(cctx, "UPDATE lk SET id = $1", mode, 3)
			errc <- err
		}()
		ts.waitLockWaiters(1)
		start := time.Now()
		cancel()
		err = <-errc
		if pe := pgErr(err); pe == nil || pe.Code != "57014" || pe.Message != "canceling statement due to user request" {
			t.Fatalf("%s: err %v", mode, err)
		}
		if d := time.Since(start); d > 5*time.Second {
			t.Fatalf("cancel took %v", d)
		}
		// The connection survives the cancellation.
		var n int
		if err := waiter.QueryRow(ctx, "SELECT 7").Scan(&n); err != nil || n != 7 {
			t.Fatal(n, err)
		}
	}
	_ = tx.Rollback(ctx)

	// statement_timeout reports 57014 too.
	if _, err := waiter.Exec(ctx, "SET statement_timeout = 100"); err != nil {
		t.Fatal(err)
	}
	tx, _ = holder.Begin(ctx)
	_, _ = tx.Exec(ctx, "UPDATE lk SET id = 2")
	_, err = waiter.Exec(ctx, "UPDATE lk SET id = 3")
	if pe := wantCode(t, err, "57014"); pe.Message != "canceling statement due to statement timeout" {
		t.Errorf("message %q", pe.Message)
	}
	_ = tx.Rollback(ctx)

	// A cancel request while idle does nothing.
	if err := waiter.PgConn().CancelRequest(ctx); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	if _, err := waiter.Exec(ctx, "SELECT 1"); err != nil {
		t.Fatal(err)
	}
}

func TestRestartPersistence(t *testing.T) {
	ts := startServer(t, pgwire.Config{})
	ctx := context.Background()
	c := ts.connect("")
	if _, err := c.Exec(ctx, "CREATE TABLE keep (id int, s text)"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Exec(ctx, "INSERT INTO keep VALUES ($1, $2)", 1, "committed"); err != nil {
		t.Fatal(err)
	}
	// An open transaction is rolled back by the shutdown.
	tx, err := c.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, "INSERT INTO keep VALUES ($1, $2)", 2, "uncommitted"); err != nil {
		t.Fatal(err)
	}
	ts.stop()
	// The client sees FATAL 57P01.
	_, err = tx.Exec(ctx, "SELECT 1")
	if pe := pgErr(err); pe != nil && pe.Code != "57P01" {
		t.Errorf("after shutdown: %v", err)
	} else if err == nil {
		t.Error("connection survived shutdown")
	}
	ts.start(pgwire.Config{})
	c2 := ts.connect("")
	rows, _ := c2.Query(ctx, "SELECT id, s FROM keep")
	type kv struct {
		ID int32
		S  string
	}
	got, err := pgx.CollectRows(rows, pgx.RowToStructByPos[kv])
	if err != nil || len(got) != 1 || got[0].S != "committed" {
		t.Fatalf("after restart: %v %v", got, err)
	}
}

func TestShutdownCancelsRunningStatement(t *testing.T) {
	ts := startServer(t, pgwire.Config{})
	ctx := context.Background()
	holder, waiter := ts.connect(""), ts.connect("")
	if _, err := holder.Exec(ctx, "CREATE TABLE sd (id int); INSERT INTO sd VALUES (1)"); err != nil {
		t.Fatal(err)
	}
	tx, err := holder.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, "UPDATE sd SET id = 2"); err != nil {
		t.Fatal(err)
	}
	errc := make(chan error, 1)
	go func() {
		_, err := waiter.Exec(ctx, "UPDATE sd SET id = 3")
		errc <- err
	}()
	ts.waitLockWaiters(1) // the waiter is blocked on the row lock
	ts.stop()
	wantCode(t, <-errc, "57P01")
	if !waiter.IsClosed() {
		t.Error("connection open after shutdown")
	}
	ts.start(pgwire.Config{})
	var id int
	if err := ts.connect("").QueryRow(ctx, "SELECT id FROM sd").Scan(&id); err != nil || id != 1 {
		t.Fatal(id, err)
	}
}

func TestUniqueViolation(t *testing.T) {
	ts := startServer(t, pgwire.Config{})
	ctx := context.Background()
	for i, mode := range []pgx.QueryExecMode{pgx.QueryExecModeCacheStatement, pgx.QueryExecModeSimpleProtocol} {
		c := ts.connect("", mode)
		tbl := fmt.Sprintf("uv%d", i)
		if _, err := c.Exec(ctx, "CREATE TABLE "+tbl+" (id int PRIMARY KEY, name text, a int, b text, UNIQUE (a, b))"); err != nil {
			t.Fatal(err)
		}
		if _, err := c.Exec(ctx, "INSERT INTO "+tbl+" VALUES ($1, $2, $3, $4)", 1, "one", 7, "x"); err != nil {
			t.Fatal(err)
		}
		_, err := c.Exec(ctx, "INSERT INTO "+tbl+" VALUES ($1, $2, $3, $4)", 1, "uno", 8, "y")
		pe := wantCode(t, err, "23505")
		if pe.Message != `duplicate key value violates unique constraint "`+tbl+`_pkey"` || pe.Detail != "Key (id)=(1) already exists." {
			t.Errorf("%q / %q", pe.Message, pe.Detail)
		}
		_, err = c.Exec(ctx, "UPDATE "+tbl+" SET id = 2, a = $1, b = $2", 7, "x")
		if err != nil {
			t.Fatal(err)
		}
		_, err = c.Exec(ctx, "INSERT INTO "+tbl+" VALUES (3, 'three', 7, 'x')")
		pe = wantCode(t, err, "23505")
		if pe.Message != `duplicate key value violates unique constraint "`+tbl+`_a_b_key"` || pe.Detail != "Key (a, b)=(7, x) already exists." {
			t.Errorf("%q / %q", pe.Message, pe.Detail)
		}
		// Point lookups with parameters go through the index.
		var name string
		if err := c.QueryRow(ctx, "SELECT name FROM "+tbl+" WHERE id = $1", 2).Scan(&name); err != nil || name != "one" {
			t.Fatal(name, err)
		}
		rows, err := c.Query(ctx, "EXPLAIN SELECT name FROM "+tbl+" WHERE id = 2")
		if err != nil {
			t.Fatal(err)
		}
		plan, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(strings.Join(plan, "\n"), "Index Scan using "+tbl+"_pkey on "+tbl) {
			t.Errorf("plan %q", plan)
		}
		_, err = c.Exec(ctx, "DROP INDEX "+tbl+"_pkey")
		pe = wantCode(t, err, "2BP01")
		if pe.Hint != "You can drop constraint "+tbl+"_pkey on table "+tbl+" instead." {
			t.Errorf("hint %q", pe.Hint)
		}
	}
}
