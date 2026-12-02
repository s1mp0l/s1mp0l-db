package pgwire_test

import (
	"encoding/binary"
	"io"
	"net"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"

	"github.com/s1mp0l/s1mp0l-db/internal/server/pgwire"
)

// rawConn is a protocol-level client.
type rawConn struct {
	t  *testing.T
	nc net.Conn
	fe *pgproto3.Frontend
}

func (ts *testServer) dial(t *testing.T) *rawConn {
	t.Helper()
	nc, err := net.Dial("tcp", ts.addr)
	if err != nil {
		t.Fatal(err)
	}
	_ = nc.SetDeadline(time.Now().Add(20 * time.Second))
	t.Cleanup(func() { nc.Close() })
	return &rawConn{t: t, nc: nc, fe: pgproto3.NewFrontend(nc, nc)}
}

// startup connects and consumes messages up to the first ReadyForQuery.
func (ts *testServer) rawStartup(t *testing.T, params map[string]string) *rawConn {
	t.Helper()
	rc := ts.dial(t)
	if params == nil {
		params = map[string]string{"user": "raw", "database": "postgres"}
	}
	rc.fe.Send(&pgproto3.StartupMessage{ProtocolVersion: pgproto3.ProtocolVersionNumber, Parameters: params})
	rc.flush()
	rc.until('Z')
	return rc
}

func (rc *rawConn) send(msgs ...pgproto3.FrontendMessage) {
	for _, m := range msgs {
		rc.fe.Send(m)
	}
	rc.flush()
}

func (rc *rawConn) flush() {
	if err := rc.fe.Flush(); err != nil {
		rc.t.Fatal(err)
	}
}

func (rc *rawConn) recv() pgproto3.BackendMessage {
	rc.t.Helper()
	m, err := rc.fe.Receive()
	if err != nil {
		rc.t.Fatal(err)
	}
	return m
}

// msgType returns the one-letter type of a backend message.
func msgType(m pgproto3.BackendMessage) byte {
	switch m.(type) {
	case *pgproto3.AuthenticationOk:
		return 'R'
	case *pgproto3.ParameterStatus:
		return 'S'
	case *pgproto3.BackendKeyData:
		return 'K'
	case *pgproto3.ReadyForQuery:
		return 'Z'
	case *pgproto3.RowDescription:
		return 'T'
	case *pgproto3.DataRow:
		return 'D'
	case *pgproto3.CommandComplete:
		return 'C'
	case *pgproto3.EmptyQueryResponse:
		return 'I'
	case *pgproto3.ErrorResponse:
		return 'E'
	case *pgproto3.NoticeResponse:
		return 'N'
	case *pgproto3.ParseComplete:
		return '1'
	case *pgproto3.BindComplete:
		return '2'
	case *pgproto3.CloseComplete:
		return '3'
	case *pgproto3.NoData:
		return 'n'
	case *pgproto3.PortalSuspended:
		return 's'
	case *pgproto3.ParameterDescription:
		return 't'
	}
	return '?'
}

// until receives messages up to one of type typ and returns them all.
func (rc *rawConn) until(typ byte) []pgproto3.BackendMessage {
	rc.t.Helper()
	var out []pgproto3.BackendMessage
	for {
		m := rc.recv()
		// pgproto3 reuses message buffers: keep copies of what we inspect.
		out = append(out, copyMsg(m))
		if msgType(m) == typ {
			return out
		}
	}
}

func copyMsg(m pgproto3.BackendMessage) pgproto3.BackendMessage {
	switch m := m.(type) {
	case *pgproto3.DataRow:
		vals := make([][]byte, len(m.Values))
		for i, v := range m.Values {
			if v != nil {
				vals[i] = append([]byte{}, v...)
			}
		}
		return &pgproto3.DataRow{Values: vals}
	case *pgproto3.ErrorResponse:
		c := *m
		return &c
	case *pgproto3.CommandComplete:
		return &pgproto3.CommandComplete{CommandTag: append([]byte{}, m.CommandTag...)}
	case *pgproto3.RowDescription:
		fs := make([]pgproto3.FieldDescription, len(m.Fields))
		for i, f := range m.Fields {
			f.Name = append([]byte{}, f.Name...)
			fs[i] = f
		}
		return &pgproto3.RowDescription{Fields: fs}
	case *pgproto3.ParameterDescription:
		return &pgproto3.ParameterDescription{ParameterOIDs: append([]uint32{}, m.ParameterOIDs...)}
	case *pgproto3.ReadyForQuery:
		c := *m
		return &c
	}
	return m
}

func msgTypes(ms []pgproto3.BackendMessage) string {
	var b strings.Builder
	for _, m := range ms {
		b.WriteByte(msgType(m))
	}
	return b.String()
}

func (rc *rawConn) expect(want string, ms []pgproto3.BackendMessage) {
	rc.t.Helper()
	if got := msgTypes(ms); got != want {
		rc.t.Fatalf("messages %q, want %q: %+v", got, want, ms)
	}
}

func lastStatus(ms []pgproto3.BackendMessage) byte {
	return ms[len(ms)-1].(*pgproto3.ReadyForQuery).TxStatus
}

func errorIn(ms []pgproto3.BackendMessage) *pgproto3.ErrorResponse {
	for _, m := range ms {
		if e, ok := m.(*pgproto3.ErrorResponse); ok {
			return e
		}
	}
	return nil
}

// query runs a simple query and returns the messages up to ReadyForQuery.
func (rc *rawConn) query(sql string) []pgproto3.BackendMessage {
	rc.t.Helper()
	rc.send(&pgproto3.Query{String: sql})
	return rc.until('Z')
}

// expectFatal reads an ErrorResponse with severity FATAL and code, then
// EOF.
func (rc *rawConn) expectFatal(code string) {
	rc.t.Helper()
	m := rc.recv()
	e, ok := m.(*pgproto3.ErrorResponse)
	if !ok || e.Severity != "FATAL" || e.Code != code {
		rc.t.Fatalf("got %+v, want FATAL %s", m, code)
	}
	if _, err := rc.fe.Receive(); err == nil {
		rc.t.Fatal("connection still open after FATAL")
	}
}

func TestRawStartup(t *testing.T) {
	ts := startServer(t, pgwire.Config{})

	// SSLRequest and GSSENCRequest are declined, then startup proceeds.
	rc := ts.dial(t)
	for _, code := range []uint32{80877103, 80877104} {
		var b [8]byte
		binary.BigEndian.PutUint32(b[:], 8)
		binary.BigEndian.PutUint32(b[4:], code)
		if _, err := rc.nc.Write(b[:]); err != nil {
			t.Fatal(err)
		}
		var resp [1]byte
		if _, err := rc.nc.Read(resp[:]); err != nil || resp[0] != 'N' {
			t.Fatalf("response %q %v", resp, err)
		}
	}
	rc.send(&pgproto3.StartupMessage{ProtocolVersion: pgproto3.ProtocolVersionNumber, Parameters: map[string]string{"user": "u"}})
	// The database defaults to the user name.
	rc.expectFatal("3D000")

	// Protocol 3.1 and _pq_ options: NegotiateProtocolVersion.
	rc = ts.dial(t)
	rc.send(&pgproto3.StartupMessage{ProtocolVersion: 3<<16 | 1, Parameters: map[string]string{"user": "u", "database": "postgres", "_pq_.foo": "x"}})
	// pgproto3 does not decode NegotiateProtocolVersion: read it by hand.
	var hdr [5]byte
	if _, err := io.ReadFull(rc.nc, hdr[:]); err != nil || hdr[0] != 'v' {
		t.Fatalf("first message %q %v", hdr, err)
	}
	body := make([]byte, binary.BigEndian.Uint32(hdr[1:])-4)
	if _, err := io.ReadFull(rc.nc, body); err != nil {
		t.Fatal(err)
	}
	if want := "\x00\x03\x00\x00\x00\x00\x00\x01_pq_.foo\x00"; string(body) != want {
		t.Fatalf("NegotiateProtocolVersion %q, want %q", body, want)
	}
	ms := rc.until('Z')
	if msgTypes(ms) != "RSSSSSSSSSSSSSKZ" {
		t.Fatalf("startup messages %q", msgTypes(ms))
	}

	// Protocol 2 is rejected; a missing user too.
	rc = ts.dial(t)
	rc.send(&pgproto3.StartupMessage{ProtocolVersion: 2 << 16, Parameters: map[string]string{"user": "u"}})
	rc.expectFatal("0A000")
	rc = ts.dial(t)
	rc.send(&pgproto3.StartupMessage{ProtocolVersion: pgproto3.ProtocolVersionNumber, Parameters: map[string]string{"database": "postgres"}})
	rc.expectFatal("28000")

	// A bad startup packet length.
	rc = ts.dial(t)
	_, _ = rc.nc.Write([]byte{0, 0, 0, 2})
	rc.expectFatal("08P01")
}

func TestRawMalformedMessages(t *testing.T) {
	ts := startServer(t, pgwire.Config{})

	// Unknown message type: FATAL 08P01.
	rc := ts.rawStartup(t, nil)
	_, _ = rc.nc.Write([]byte{'z', 0, 0, 0, 4})
	rc.expectFatal("08P01")

	// Invalid length: FATAL 08P01.
	rc = ts.rawStartup(t, nil)
	_, _ = rc.nc.Write([]byte{'Q', 0, 0, 0, 2})
	rc.expectFatal("08P01")
	rc = ts.rawStartup(t, nil)
	_, _ = rc.nc.Write([]byte{'S', 0x7f, 0, 0, 0})
	rc.expectFatal("08P01")

	// A well-framed message with bad contents is an ERROR; the connection
	// stays usable after Sync.
	rc = ts.rawStartup(t, nil)
	_, _ = rc.nc.Write([]byte{'P', 0, 0, 0, 7, 'x', 0, 'y'}) // query string not terminated
	rc.send(&pgproto3.Sync{})
	ms := rc.until('Z')
	rc.expect("EZ", ms)
	if e := errorIn(ms); e.Code != "08P01" || e.Severity != "ERROR" {
		t.Fatalf("error %+v", e)
	}
	// Bind with too few parameters.
	rc.send(&pgproto3.Parse{Query: "SELECT $1::int"}, &pgproto3.Bind{}, &pgproto3.Sync{})
	ms = rc.until('Z')
	rc.expect("1EZ", ms)
	if e := errorIn(ms); e.Code != "08P01" || !strings.Contains(e.Message, "supplies 0 parameters") {
		t.Fatalf("error %+v", e)
	}
	ms = rc.query("SELECT 1")
	rc.expect("TDCZ", ms)
}

func TestRawSimpleQuery(t *testing.T) {
	ts := startServer(t, pgwire.Config{})
	rc := ts.rawStartup(t, nil)

	rc.expect("IZ", rc.query(""))
	rc.expect("IZ", rc.query(" ; ;"))
	ms := rc.query("CREATE TABLE t (a int, v varchar(10)); INSERT INTO t VALUES (1, 'x'); SELECT a, v FROM t; SELECT 1 WHERE false")
	rc.expect("CCTDCTCZ", ms)
	rd := ms[2].(*pgproto3.RowDescription)
	if f := rd.Fields[1]; string(f.Name) != "v" || f.DataTypeOID != 1043 || f.TypeModifier != 14 || f.DataTypeSize != -1 || f.TableOID == 0 || f.TableAttributeNumber != 2 || f.Format != 0 {
		t.Errorf("field %+v", f)
	}
	if tag := string(ms[1].(*pgproto3.CommandComplete).CommandTag); tag != "INSERT 0 1" {
		t.Errorf("tag %q", tag)
	}

	// Multi-statement strings run in one implicit transaction.
	ms = rc.query("INSERT INTO t VALUES (2, 'y'); INSERT INTO t VALUES (3, 'z'); SELECT 1/0; INSERT INTO t VALUES (4, 'w')")
	rc.expect("CCEZ", ms)
	if lastStatus(ms) != 'I' {
		t.Fatalf("status %c", lastStatus(ms))
	}
	ms = rc.query("SELECT a FROM t")
	rc.expect("TDCZ", ms)

	// Syntax errors carry the position in the whole string.
	ms = rc.query("SELECT 1; SELECT 2 +")
	rc.expect("EZ", ms)
	if e := errorIn(ms); e.Code != "42601" || e.Position != 21 {
		t.Fatalf("error %+v", e)
	}

	// Transaction status in ReadyForQuery; BEGIN inside a string.
	ms = rc.query("INSERT INTO t VALUES (5, 'a'); BEGIN; INSERT INTO t VALUES (6, 'b')")
	if lastStatus(ms) != 'T' {
		t.Fatalf("status %c", lastStatus(ms))
	}
	ms = rc.query("SELECT 1/0")
	if lastStatus(ms) != 'E' {
		t.Fatalf("status %c", lastStatus(ms))
	}
	ms = rc.query("SELECT 1")
	if e := errorIn(ms); e == nil || e.Code != "25P02" {
		t.Fatalf("%+v", ms)
	}
	ms = rc.query("ROLLBACK")
	rc.expect("CZ", ms)
	if lastStatus(ms) != 'I' {
		t.Fatalf("status %c", lastStatus(ms))
	}
	ms = rc.query("SELECT a FROM t")
	rc.expect("TDCZ", ms) // only row 1: the rest was rolled back

	// Notices come before CommandComplete.
	ms = rc.query("DROP TABLE IF EXISTS nope")
	rc.expect("NCZ", ms)
}

func TestRawExtendedQuery(t *testing.T) {
	ts := startServer(t, pgwire.Config{})
	rc := ts.rawStartup(t, nil)
	rc.query("CREATE TABLE e (a int, b text)")

	// Describe a statement: parameter types inferred, row description.
	rc.send(&pgproto3.Parse{Name: "s1", Query: "SELECT a, b FROM e WHERE a > $1 ORDER BY a"},
		&pgproto3.Describe{ObjectType: 'S', Name: "s1"}, &pgproto3.Sync{})
	ms := rc.until('Z')
	rc.expect("1tTZ", ms)
	if pd := ms[1].(*pgproto3.ParameterDescription); !reflect.DeepEqual(pd.ParameterOIDs, []uint32{23}) {
		t.Fatalf("parameters %v", pd.ParameterOIDs)
	}
	// Statements without rows: NoData.
	rc.send(&pgproto3.Parse{Name: "ins", Query: "INSERT INTO e VALUES ($1, $2)", ParameterOIDs: []uint32{20}},
		&pgproto3.Describe{ObjectType: 'S', Name: "ins"}, &pgproto3.Sync{})
	ms = rc.until('Z')
	rc.expect("1tnZ", ms)
	if pd := ms[1].(*pgproto3.ParameterDescription); !reflect.DeepEqual(pd.ParameterOIDs, []uint32{20, 25}) {
		t.Fatalf("parameters %v", pd.ParameterOIDs)
	}
	// Duplicate names are 42P05.
	rc.send(&pgproto3.Parse{Name: "ins", Query: "SELECT 1"}, &pgproto3.Sync{})
	if e := errorIn(rc.until('Z')); e == nil || e.Code != "42P05" {
		t.Fatal(e)
	}

	// Several executes in one batch, committed at Sync.
	var msgs []pgproto3.FrontendMessage
	for i := 1; i <= 5; i++ {
		msgs = append(msgs, &pgproto3.Bind{PreparedStatement: "ins", Parameters: [][]byte{[]byte(strconv.Itoa(i)), []byte("v" + strconv.Itoa(i))}},
			&pgproto3.Execute{})
	}
	rc.send(append(msgs, &pgproto3.Sync{})...)
	rc.expect("2C2C2C2C2CZ", rc.until('Z'))

	// Execute with a row limit suspends the portal.
	rc.send(&pgproto3.Bind{DestinationPortal: "p", PreparedStatement: "s1", Parameters: [][]byte{[]byte("0")}, ResultFormatCodes: []int16{1, 0}},
		&pgproto3.Describe{ObjectType: 'P', Name: "p"},
		&pgproto3.Execute{Portal: "p", MaxRows: 2}, &pgproto3.Execute{Portal: "p", MaxRows: 2},
		&pgproto3.Execute{Portal: "p", MaxRows: 2}, &pgproto3.Sync{})
	ms = rc.until('Z')
	rc.expect("2TDDsDDsDCZ", ms)
	if f := ms[1].(*pgproto3.RowDescription).Fields; f[0].Format != 1 || f[1].Format != 0 {
		t.Fatalf("formats %+v", f)
	}
	if v := ms[2].(*pgproto3.DataRow).Values[0]; !reflect.DeepEqual(v, []byte{0, 0, 0, 1}) {
		t.Fatalf("binary int4 %x", v)
	}
	if tag := string(ms[9].(*pgproto3.CommandComplete).CommandTag); tag != "SELECT 1" {
		t.Errorf("tag %q", tag)
	}
	// The portal is gone after the transaction ended.
	rc.send(&pgproto3.Execute{Portal: "p"}, &pgproto3.Sync{})
	if e := errorIn(rc.until('Z')); e == nil || e.Code != "34000" {
		t.Fatal(e)
	}

	// An error in the middle of a batch skips everything up to Sync and
	// rolls back the batch's implicit transaction.
	rc.send(&pgproto3.Bind{PreparedStatement: "ins", Parameters: [][]byte{[]byte("10"), []byte("x")}}, &pgproto3.Execute{},
		&pgproto3.Parse{Query: "SELECT 1/0"}, &pgproto3.Bind{}, &pgproto3.Execute{},
		&pgproto3.Bind{PreparedStatement: "ins", Parameters: [][]byte{[]byte("11"), []byte("y")}}, &pgproto3.Execute{},
		&pgproto3.Parse{Query: "SELEC"}, &pgproto3.Sync{})
	ms = rc.until('Z')
	rc.expect("2C12EZ", ms)
	if e := errorIn(ms); e.Code != "22012" || lastStatus(ms) != 'I' {
		t.Fatalf("%+v", ms)
	}
	ms = rc.query("SELECT a FROM e WHERE a >= 10")
	rc.expect("TCZ", ms)

	// Extended protocol inside an explicit block: an error fails the
	// block, Bind/Execute then fail with 25P02 until ROLLBACK.
	rc.query("BEGIN")
	rc.send(&pgproto3.Parse{Query: "SELECT 1/0"}, &pgproto3.Bind{}, &pgproto3.Execute{}, &pgproto3.Sync{})
	ms = rc.until('Z')
	if lastStatus(ms) != 'E' {
		t.Fatalf("status %c", lastStatus(ms))
	}
	rc.send(&pgproto3.Bind{PreparedStatement: "s1", Parameters: [][]byte{[]byte("0")}}, &pgproto3.Sync{})
	if e := errorIn(rc.until('Z')); e == nil || e.Code != "25P02" {
		t.Fatal(e)
	}
	rc.send(&pgproto3.Parse{Name: "rb", Query: "ROLLBACK"}, &pgproto3.Bind{PreparedStatement: "rb"}, &pgproto3.Execute{}, &pgproto3.Sync{})
	ms = rc.until('Z')
	rc.expect("12CZ", ms)
	if lastStatus(ms) != 'I' {
		t.Fatalf("status %c", lastStatus(ms))
	}

	// Close, then the statement is gone; Flush returns pending output.
	rc.send(&pgproto3.Close{ObjectType: 'S', Name: "s1"}, &pgproto3.Flush{})
	rc.expect("3", []pgproto3.BackendMessage{copyMsg(rc.recv())})
	rc.send(&pgproto3.Describe{ObjectType: 'S', Name: "s1"}, &pgproto3.Sync{})
	if e := errorIn(rc.until('Z')); e == nil || e.Code != "26000" {
		t.Fatal(e)
	}

	// An empty query through the extended protocol.
	rc.send(&pgproto3.Parse{Query: ""}, &pgproto3.Bind{}, &pgproto3.Describe{ObjectType: 'P'}, &pgproto3.Execute{}, &pgproto3.Sync{})
	rc.expect("12nIZ", rc.until('Z'))

	// Terminate closes the connection.
	rc.send(&pgproto3.Terminate{})
	if _, err := rc.fe.Receive(); err == nil {
		t.Fatal("connection open after Terminate")
	}
}

func TestRawShutdownAndLimits(t *testing.T) {
	ts := startServer(t, pgwire.Config{MaxConnections: 1})
	rc := ts.rawStartup(t, nil)
	// The limit counts sessions; a second one is refused.
	rc2 := ts.dial(t)
	rc2.send(&pgproto3.StartupMessage{ProtocolVersion: pgproto3.ProtocolVersionNumber, Parameters: map[string]string{"user": "u", "database": "postgres"}})
	rc2.expectFatal("53300")
	// A cancel request is not a session.
	rc3 := ts.dial(t)
	rc3.send(&pgproto3.CancelRequest{ProcessID: 1, SecretKey: 2})
	if _, err := rc3.fe.Receive(); err == nil {
		t.Fatal("cancel connection not closed")
	}
	rc.query("BEGIN")
	ts.stop()
	rc.expectFatal("57P01")
}

func TestRawPortalLifetime(t *testing.T) {
	ts := startServer(t, pgwire.Config{})
	rc := ts.rawStartup(t, nil)
	rc.query("CREATE TABLE pl (a int); INSERT INTO pl VALUES (1), (2), (3)")
	rc.send(&pgproto3.Parse{Name: "sel", Query: "SELECT a FROM pl ORDER BY a"},
		&pgproto3.Parse{Name: "commit", Query: "COMMIT"}, &pgproto3.Sync{})
	rc.expect("11Z", rc.until('Z'))

	// In a transaction block a named portal survives Sync ...
	rc.query("BEGIN")
	rc.send(&pgproto3.Bind{DestinationPortal: "p", PreparedStatement: "sel"},
		&pgproto3.Execute{Portal: "p", MaxRows: 1}, &pgproto3.Sync{})
	rc.expect("2DsZ", rc.until('Z'))
	rc.send(&pgproto3.Execute{Portal: "p", MaxRows: 1}, &pgproto3.Sync{})
	rc.expect("DsZ", rc.until('Z'))
	// ... and a second portal of the same name is 42P03.
	rc.send(&pgproto3.Bind{DestinationPortal: "p", PreparedStatement: "sel"}, &pgproto3.Sync{})
	if e := errorIn(rc.until('Z')); e == nil || e.Code != "42P03" {
		t.Fatal(e)
	}
	rc.query("ROLLBACK")
	// The block ended: the portal is gone and the name is free again.
	rc.send(&pgproto3.Execute{Portal: "p"}, &pgproto3.Sync{})
	if e := errorIn(rc.until('Z')); e == nil || e.Code != "34000" {
		t.Fatal(e)
	}

	// A COMMIT executed in the middle of a batch destroys the portals of
	// the transaction at once, not only at Sync.
	rc.query("BEGIN")
	rc.send(&pgproto3.Bind{DestinationPortal: "p", PreparedStatement: "sel"},
		&pgproto3.Execute{Portal: "p", MaxRows: 1},
		&pgproto3.Bind{PreparedStatement: "commit"}, &pgproto3.Execute{},
		&pgproto3.Execute{Portal: "p", MaxRows: 1}, &pgproto3.Sync{})
	ms := rc.until('Z')
	rc.expect("2Ds2CEZ", ms)
	if e := errorIn(ms); e.Code != "34000" || lastStatus(ms) != 'I' {
		t.Fatalf("%+v", ms)
	}

	// Outside a block portals end at Sync; the unnamed one is replaced by
	// the next Bind.
	rc.send(&pgproto3.Bind{DestinationPortal: "q", PreparedStatement: "sel"}, &pgproto3.Sync{})
	rc.expect("2Z", rc.until('Z'))
	rc.send(&pgproto3.Execute{Portal: "q"}, &pgproto3.Sync{})
	if e := errorIn(rc.until('Z')); e == nil || e.Code != "34000" {
		t.Fatal(e)
	}
	rc.send(&pgproto3.Bind{PreparedStatement: "sel"}, &pgproto3.Bind{PreparedStatement: "sel"},
		&pgproto3.Execute{}, &pgproto3.Sync{})
	rc.expect("22DDDCZ", rc.until('Z'))
}

func TestRawShutdownDuringStartup(t *testing.T) {
	ts := startServer(t, pgwire.Config{Auth: pgwire.AuthPassword, Users: map[string]string{"u": "pw"}})
	// One connection sends nothing; another waits in authentication.
	idle := ts.dial(t)
	auth := ts.dial(t)
	auth.send(&pgproto3.StartupMessage{ProtocolVersion: pgproto3.ProtocolVersionNumber, Parameters: map[string]string{"user": "u", "database": "postgres"}})
	if _, ok := auth.recv().(*pgproto3.AuthenticationCleartextPassword); !ok {
		t.Fatal("no password request")
	}
	start := time.Now()
	ts.stop()
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("shutdown took %v", d)
	}
	auth.expectFatal("57P01")
	idle.expectFatal("57P01")
}
