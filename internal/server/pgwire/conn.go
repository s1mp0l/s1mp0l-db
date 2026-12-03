package pgwire

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/s1mp0l/s1mp0l-db/internal/catalog"
	"github.com/s1mp0l/s1mp0l-db/internal/errs"
	"github.com/s1mp0l/s1mp0l-db/internal/sql/ast"
	"github.com/s1mp0l/s1mp0l-db/internal/sql/parser"
	"github.com/s1mp0l/s1mp0l-db/internal/sql/session"
	"github.com/s1mp0l/s1mp0l-db/internal/types"
)

// flushThreshold is the output buffer size above which DataRows are
// written to the network immediately.
const flushThreshold = 64 << 10

// reportedParams are the settings sent as ParameterStatus (PostgreSQL's
// GUC_REPORT settings), by display name.
var reportedParams = []string{
	"application_name", "client_encoding", "DateStyle", "default_transaction_read_only",
	"in_hot_standby", "integer_datetimes", "IntervalStyle", "is_superuser", "server_encoding",
	"server_version", "session_authorization", "standard_conforming_strings", "TimeZone",
}

// portal is a bound statement (Bind), materialized on first Execute.
type portal struct {
	stmt    *session.Prepared
	params  []types.Datum
	formats []int16 // result formats per column; nil: all text

	// blockSeq is the session's BlockSeq at Bind: the portal is gone once
	// the transaction it was created in ends.
	blockSeq uint64

	res  *session.Result // nil until executed
	pos  int             // rows already sent
	done bool
}

// newConn prepares a new connection. The startup phase must not take
// forever (PostgreSQL's authentication_timeout): its deadline is set
// here, before Shutdown can see the connection and interrupt it.
func newConn(s *Server, nc net.Conn) *conn {
	if tc, ok := nc.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
		_ = tc.SetKeepAlive(true)
	}
	_ = nc.SetDeadline(time.Now().Add(time.Minute))
	return &conn{srv: s, nc: nc, rd: bufio.NewReaderSize(nc, 16<<10)}
}

func (c *conn) serve() {
	s, nc := c.srv, c.nc
	defer nc.Close()
	ok, err := c.startup()
	if err != nil {
		c.sendFatal(err)
		if c.sess != nil {
			_ = c.sess.Close()
		}
		if c.pid != 0 {
			s.unregister(c)
		}
		return
	}
	if !ok {
		return
	}
	defer s.unregister(c)
	_ = nc.SetDeadline(time.Time{})
	defer func() {
		if err := c.sess.Close(); err != nil {
			s.logf("pgwire: closing session %d: %v", c.pid, err)
		}
	}()
	if err := c.loop(); err != nil {
		c.sendFatal(err)
	}
}

// sendFatal reports err as FATAL if it is a protocol or termination
// error; I/O errors just end the connection.
func (c *conn) sendFatal(err error) {
	if c.terminating.Load() {
		err = fatalErr(codeAdminShutdown, "terminating connection due to administrator command")
	}
	var pe *protoError
	if !errors.As(err, &pe) || !pe.fatal {
		if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, net.ErrClosed) {
			c.srv.logf("pgwire: connection %d: %v", c.pid, err)
		}
		return
	}
	_ = c.nc.SetWriteDeadline(time.Now().Add(5 * time.Second))
	c.writeError(err, "FATAL")
	_ = c.flush()
}

func (c *conn) flush() error { return c.out.flushTo(c.nc) }

// ---------------------------------------------------------------------------
// Startup

// startup handles the startup phase. It returns false if the connection
// should be closed silently (CancelRequest).
func (c *conn) startup() (bool, error) {
	for {
		body, err := readStartup(c.rd)
		if err != nil {
			return false, err
		}
		code := binary.BigEndian.Uint32(body)
		switch code {
		case sslRequestCode, gssRequestCode:
			if len(body) != 4 {
				return false, fatalErr(codeProtocolViolation, "invalid length of startup packet")
			}
			if _, err := c.nc.Write([]byte{'N'}); err != nil {
				return false, err
			}
			continue
		case cancelRequestCd:
			if len(body) != 12 {
				return false, nil
			}
			c.srv.cancelRequest(binary.BigEndian.Uint32(body[4:]), binary.BigEndian.Uint32(body[8:]))
			return false, nil
		}
		if code>>16 != 3 {
			return false, fatalErr(errs.FeatureNotSupported, "unsupported frontend protocol %d.%d: server supports 3.0 to 3.0", code>>16, code&0xffff)
		}
		return true, c.startSession(code, body[4:])
	}
}

func (c *conn) startSession(version uint32, body []byte) error {
	r := &msgReader{b: body}
	params := map[string]string{}
	var order []string
	var unknownOpts []string
	for {
		name := r.string()
		if r.err != nil {
			return fatalErr(codeProtocolViolation, "invalid startup packet layout: expected terminator as last byte")
		}
		if name == "" {
			break
		}
		value := r.string()
		if r.err != nil {
			return fatalErr(codeProtocolViolation, "invalid startup packet layout: expected terminator as last byte")
		}
		if strings.HasPrefix(name, "_pq_.") {
			unknownOpts = append(unknownOpts, name)
			continue
		}
		if _, dup := params[name]; !dup {
			order = append(order, name)
		}
		params[name] = value
	}
	c.srv.register(c)
	c.user = params["user"]
	if c.user == "" {
		return fatalErr(codeInvalidAuthorization, "no PostgreSQL user name specified in startup packet")
	}
	c.database = params["database"]
	if c.database == "" {
		c.database = c.user
	}
	if params["replication"] != "" && params["replication"] != "false" && params["replication"] != "off" && params["replication"] != "0" {
		return fatalErr(errs.FeatureNotSupported, "replication connections are not supported")
	}
	if version&0xffff != 0 || len(unknownOpts) > 0 {
		// NegotiateProtocolVersion: we speak 3.0 and no protocol options.
		c.out.begin('v')
		c.out.int32(protocolV3)
		c.out.int32(int32(len(unknownOpts)))
		for _, o := range unknownOpts {
			c.out.string(o)
		}
		c.out.finish()
	}
	if err := c.authenticate(); err != nil {
		return err
	}
	if c.database != catalog.DatabaseName && (c.srv.cfg.Database == "" || c.database != c.srv.cfg.Database) {
		return fatalErr(codeInvalidCatalogName, "database \"%s\" does not exist", c.database)
	}
	if err := c.srv.admit(c); err != nil {
		return err
	}
	c.sess = c.srv.cfg.DB.NewSession()
	c.sess.SetUser(c.user)
	for _, name := range order {
		switch name {
		case "user", "database", "replication":
			continue
		case "options":
			if err := c.applyOptions(params[name]); err != nil {
				return err
			}
			continue
		}
		if err := c.sess.SetStartupOption(name, params[name]); err != nil {
			return &protoError{fatal: true, err: asErrsError(err)}
		}
	}
	c.out.begin('R')
	c.out.int32(authOK)
	c.out.finish()
	c.reported = map[string]string{}
	c.reportParams()
	c.out.begin('K')
	c.out.int32(int32(c.pid))
	c.out.int32(int32(c.secret))
	c.out.finish()
	c.readyForQuery()
	return c.flush()
}

// applyOptions applies the "options" startup parameter: command-line
// switches "-c name=value" and "--name=value" (backslash escapes spaces).
func (c *conn) applyOptions(opts string) error {
	var words []string
	var cur strings.Builder
	esc, have := false, false
	for _, r := range opts {
		switch {
		case esc:
			cur.WriteRune(r)
			esc = false
		case r == '\\':
			esc, have = true, true
		case r == ' ' || r == '\t' || r == '\n':
			if have {
				words = append(words, cur.String())
				cur.Reset()
				have = false
			}
		default:
			cur.WriteRune(r)
			have = true
		}
	}
	if have {
		words = append(words, cur.String())
	}
	for i := 0; i < len(words); i++ {
		var kv string
		switch w := words[i]; {
		case w == "-c" && i+1 < len(words):
			i++
			kv = words[i]
		case strings.HasPrefix(w, "-c"):
			kv = w[2:]
		case strings.HasPrefix(w, "--"):
			kv = w[2:]
		default:
			return fatalErr(codeProtocolViolation, "invalid command-line argument for server process: %s", w)
		}
		name, value, ok := strings.Cut(kv, "=")
		if !ok {
			return fatalErr(errs.SyntaxError, "-c %s requires a value", kv)
		}
		name = strings.ReplaceAll(name, "-", "_")
		if err := c.sess.SetStartupOption(name, value); err != nil {
			return &protoError{fatal: true, err: asErrsError(err)}
		}
	}
	return nil
}

func asErrsError(err error) *errs.Error {
	var e *errs.Error
	if errors.As(err, &e) {
		return e
	}
	return &errs.Error{Code: errs.CodeOf(err), Message: err.Error()}
}

// reportParams sends ParameterStatus for reported settings whose value
// changed since they were last sent.
func (c *conn) reportParams() {
	for _, name := range reportedParams {
		v, _, ok := c.sess.Setting(name)
		if !ok {
			continue
		}
		if old, sent := c.reported[name]; sent && old == v {
			continue
		}
		c.reported[name] = v
		c.out.begin('S')
		c.out.string(name)
		c.out.string(v)
		c.out.finish()
	}
}

func (c *conn) readyForQuery() {
	c.reportParams()
	c.out.begin('Z')
	c.out.byte(byte(c.sess.Status()))
	c.out.finish()
}

// ---------------------------------------------------------------------------
// Cancellation

// stmtContext returns the context for running a statement; a
// CancelRequest or Shutdown cancels it.
func (c *conn) stmtContext() (context.Context, func()) {
	ctx, cancel := context.WithCancel(c.srv.ctx)
	c.stmtMu.Lock()
	c.stmtCancel = cancel
	c.stmtMu.Unlock()
	return ctx, func() {
		c.stmtMu.Lock()
		c.stmtCancel = nil
		c.stmtMu.Unlock()
		cancel()
	}
}

func (c *conn) cancelRunning() {
	c.stmtMu.Lock()
	defer c.stmtMu.Unlock()
	if c.stmtCancel != nil {
		c.stmtCancel()
	}
}

// terminate makes the connection end with FATAL 57P01: it cancels the
// running statement and interrupts a blocked read.
func (c *conn) terminate() {
	c.terminating.Store(true)
	c.cancelRunning()
	_ = c.nc.SetReadDeadline(time.Now())
}

// ---------------------------------------------------------------------------
// Message loop

func (c *conn) loop() error {
	for {
		if c.terminating.Load() {
			return fatalErr(codeAdminShutdown, "terminating connection due to administrator command")
		}
		typ, body, err := readMessage(c.rd)
		if err != nil {
			return err
		}
		if c.ignoreTillSync && typ != msgSync && typ != msgTerminate {
			continue
		}
		switch typ {
		case msgQuery:
			err = c.handleQuery(body)
		case msgParse, msgBind, msgDescribe, msgExecute, msgClose:
			if !c.extended {
				c.extended = true
				c.sess.BeginImplicit(false)
			}
			switch typ {
			case msgParse:
				err = c.handleParse(body)
			case msgBind:
				err = c.handleBind(body)
			case msgDescribe:
				err = c.handleDescribe(body)
			case msgExecute:
				err = c.handleExecute(body)
			case msgClose:
				err = c.handleClose(body)
			}
			if err != nil {
				var pe *protoError
				if errors.As(err, &pe) && pe.fatal {
					return err
				}
				if !isIOError(err) && !c.terminating.Load() {
					c.sess.FailStatement(err)
					c.writeError(err, "ERROR")
					c.ignoreTillSync = true
					err = nil
				}
			}
		case msgSync:
			c.ignoreTillSync = false
			c.endExtended()
			c.readyForQuery()
			err = c.flush()
		case msgFlush:
			err = c.flush()
		case msgTerminate:
			return nil
		case msgCopyData, msgCopyDone, msgCopyFail:
			// Ignored outside COPY, as in PostgreSQL.
		case msgFuncCall:
			c.writeError(errs.New(errs.FeatureNotSupported, "the function call protocol is not supported"), "ERROR")
			c.readyForQuery()
			err = c.flush()
		default:
			return fatalErr(codeProtocolViolation, "invalid frontend message type %d", typ)
		}
		if err != nil {
			return err
		}
	}
}

func isIOError(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed)
}

// endExtended ends the implicit transaction of an extended-protocol batch
// (Sync) and drops the portals if the transaction ended.
func (c *conn) endExtended() {
	if c.extended {
		c.extended = false
		if err := c.sess.EndImplicit(); err != nil {
			c.writeError(err, "ERROR")
		}
	}
	c.dropPortalsIfIdle()
}

func (c *conn) dropPortalsIfIdle() {
	if c.sess.Status() == session.TxIdle {
		c.portals = nil
	}
}

// writeError appends an ErrorResponse (severity "ERROR" or "FATAL").
func (c *conn) writeError(err error, severity string) {
	msg := err.Error()
	var detail, hint string
	var e *errs.Error
	if errors.As(err, &e) {
		detail, hint = e.Detail, e.Hint
	}
	c.out.begin('E')
	c.out.byte('S')
	c.out.string(severity)
	c.out.byte('V')
	c.out.string(severity)
	c.out.byte('C')
	c.out.string(string(errs.CodeOf(err)))
	c.out.byte('M')
	c.out.string(msg)
	if detail != "" {
		c.out.byte('D')
		c.out.string(detail)
	}
	if hint != "" {
		c.out.byte('H')
		c.out.string(hint)
	}
	var pe *parser.Error
	if errors.As(err, &pe) && pe.Position > 0 {
		c.out.byte('P')
		c.out.string(strconv.Itoa(pe.Position))
	}
	c.out.byte(0)
	c.out.finish()
}

// writeNotices appends NoticeResponses, filtered by client_min_messages.
func (c *conn) writeNotices(ns []session.Notice) {
	if len(ns) == 0 {
		return
	}
	minLevel, _, _ := c.sess.Setting("client_min_messages")
	for _, n := range ns {
		switch minLevel {
		case "error":
			continue
		case "warning":
			if n.Severity == "NOTICE" {
				continue
			}
		}
		c.out.begin('N')
		c.out.byte('S')
		c.out.string(n.Severity)
		c.out.byte('V')
		c.out.string(n.Severity)
		c.out.byte('C')
		code := n.Code
		if code == "" {
			code = errs.SuccessfulCompletion
		}
		c.out.string(string(code))
		c.out.byte('M')
		c.out.string(n.Message)
		c.out.byte(0)
		c.out.finish()
	}
}

func (c *conn) writeTag(tag string) {
	c.out.begin('C')
	c.out.string(tag)
	c.out.finish()
}

// writeRows appends DataRows, flushing the buffer when it grows large.
func (c *conn) writeRows(rows [][]types.Datum, formats []int16) error {
	for _, row := range rows {
		writeDataRow(&c.out, row, formats)
		if len(c.out.buf) > flushThreshold {
			if err := c.flush(); err != nil {
				return err
			}
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// Simple query

func (c *conn) handleQuery(body []byte) error {
	r := &msgReader{b: body}
	sql := r.string()
	if err := r.end(); err != nil {
		c.writeError(err, "ERROR")
		c.readyForQuery()
		return c.flush()
	}
	// A Query message outside a Sync'ed batch ends the batch's implicit
	// transaction first.
	if c.extended {
		c.endExtended()
	}
	c.sess.ClosePrepared("") // the simple protocol drops the unnamed statement
	delete(c.portals, "")
	ctx, done := c.stmtContext()
	n, err := c.sess.ExecSimple(ctx, sql, func(res *session.Result) error {
		c.writeNotices(res.Notices)
		if res.Columns != nil {
			writeRowDescription(&c.out, res.Columns, nil)
			if err := c.writeRows(res.Rows, nil); err != nil {
				return err
			}
		}
		c.writeTag(res.Tag)
		if res.Tag == "DISCARD ALL" {
			c.portals = nil
		}
		return nil
	})
	done()
	if err != nil {
		if isIOError(err) || c.terminating.Load() {
			return err
		}
		c.writeError(err, "ERROR")
	} else if n == 0 {
		c.out.begin('I')
		c.out.finish()
	}
	c.dropPortalsIfIdle()
	c.readyForQuery()
	return c.flush()
}

// ---------------------------------------------------------------------------
// Extended query

func (c *conn) handleParse(body []byte) error {
	r := &msgReader{b: body}
	name := r.string()
	sql := r.string()
	n := r.int16()
	if n < 0 {
		return protoErr("invalid number of parameter types")
	}
	ptypes := make([]types.ID, 0, n)
	var typeErr error
	for i := 0; i < n && r.err == nil; i++ {
		t, err := paramType(uint32(r.int32()))
		if err != nil && typeErr == nil {
			typeErr = err
		}
		ptypes = append(ptypes, t)
	}
	if err := r.end(); err != nil {
		return err
	}
	if typeErr != nil {
		return typeErr
	}
	if name != "" {
		if _, exists := c.sess.PreparedStmt(name); exists {
			return errs.New(session.CodeDuplicatePreparedStatement, "prepared statement \"%s\" already exists", name)
		}
	}
	ctx, done := c.stmtContext()
	p, err := c.sess.Prepare(ctx, sql, ptypes)
	done()
	if err != nil {
		return err
	}
	if err := c.sess.StorePrepared(name, p); err != nil {
		return err
	}
	c.out.begin('1')
	c.out.finish()
	return nil
}

func (c *conn) lookupStmt(name string) (*session.Prepared, error) {
	p, ok := c.sess.PreparedStmt(name)
	if !ok {
		if name == "" {
			return nil, errs.New(codeInvalidSQLStatementName, "unnamed prepared statement does not exist")
		}
		return nil, errs.New(codeInvalidSQLStatementName, "prepared statement \"%s\" does not exist", name)
	}
	return p, nil
}

// readFormats reads a format-code list (count + codes).
func readFormats(r *msgReader) ([]int16, error) {
	n := r.int16()
	if n < 0 {
		return nil, protoErr("invalid number of format codes")
	}
	f := make([]int16, n)
	for i := range f {
		f[i] = int16(r.int16())
		if r.err == nil && f[i] != 0 && f[i] != 1 {
			return nil, protoErr("unsupported format code: %d", f[i])
		}
	}
	return f, r.err
}

// expandFormats applies a format-code list to n values: none means text,
// one applies to all; otherwise there must be one per value.
func expandFormats(f []int16, n int) ([]int16, bool) {
	switch {
	case len(f) == 0:
		return make([]int16, n), true
	case len(f) == 1:
		out := make([]int16, n)
		for i := range out {
			out[i] = f[0]
		}
		return out, true
	}
	return f, len(f) == n
}

func (c *conn) handleBind(body []byte) error {
	r := &msgReader{b: body}
	portalName := r.string()
	stmtName := r.string()
	pformats, err := readFormats(r)
	if err != nil {
		return err
	}
	np := r.int16()
	if np < 0 {
		return protoErr("invalid number of parameters")
	}
	values := make([][]byte, np)
	for i := range values {
		l := r.int32()
		if l == -1 {
			continue
		}
		if l < 0 {
			return protoErr("invalid parameter length")
		}
		values[i] = r.bytes(int(l))
		if values[i] == nil && r.err == nil {
			values[i] = []byte{}
		}
	}
	rformats, err := readFormats(r)
	if err != nil {
		return err
	}
	if err := r.end(); err != nil {
		return err
	}
	p, err := c.lookupStmt(stmtName)
	if err != nil {
		return err
	}
	if c.sess.Status() == session.TxFailed && !isExitStmt(p) {
		return errs.New(errs.InFailedSQLTransaction, "current transaction is aborted, commands ignored until end of transaction block")
	}
	if len(pformats) > 1 && len(pformats) != np {
		return protoErr("bind message has %d parameter formats but %d parameters", len(pformats), np)
	}
	if np != len(p.ParamTypes) {
		return protoErr("bind message supplies %d parameters, but prepared statement \"%s\" requires %d", np, stmtName, len(p.ParamTypes))
	}
	pf, _ := expandFormats(pformats, np)
	params := make([]types.Datum, np)
	for i, v := range values {
		d, err := decodeParam(i+1, p.ParamTypes[i], pf[i], v)
		if err != nil {
			return err
		}
		params[i] = d
	}
	var formats []int16
	if p.Columns != nil {
		var ok bool
		if formats, ok = expandFormats(rformats, len(p.Columns)); !ok {
			return protoErr("bind message has %d result formats but query has %d columns", len(rformats), len(p.Columns))
		}
	}
	if portalName != "" {
		if _, err := c.lookupPortal(portalName); err == nil {
			return errs.New(codeDuplicateCursor, "portal \"%s\" already exists", portalName)
		}
	}
	if c.portals == nil {
		c.portals = map[string]*portal{}
	}
	c.portals[portalName] = &portal{stmt: p, params: params, formats: formats, blockSeq: c.sess.BlockSeq()}
	c.out.begin('2')
	c.out.finish()
	return nil
}

func isExitStmt(p *session.Prepared) bool {
	switch p.Stmt.(type) {
	case *ast.CommitStmt, *ast.RollbackStmt:
		return true
	}
	return false
}

func (c *conn) lookupPortal(name string) (*portal, error) {
	p, ok := c.portals[name]
	if ok && p.blockSeq != c.sess.BlockSeq() {
		// The transaction the portal was created in has ended: portals
		// do not survive their transaction (no WITH HOLD cursors).
		delete(c.portals, name)
		ok = false
	}
	if !ok {
		return nil, errs.New(codeInvalidCursorName, "portal \"%s\" does not exist", name)
	}
	return p, nil
}

func (c *conn) handleDescribe(body []byte) error {
	r := &msgReader{b: body}
	kind := r.byte()
	name := r.string()
	if err := r.end(); err != nil {
		return err
	}
	switch kind {
	case 'S':
		p, err := c.lookupStmt(name)
		if err != nil {
			return err
		}
		if c.sess.Status() == session.TxFailed && p.Columns != nil {
			return errs.New(errs.InFailedSQLTransaction, "current transaction is aborted, commands ignored until end of transaction block")
		}
		c.out.begin('t')
		c.out.int16(len(p.ParamTypes))
		for _, t := range p.ParamTypes {
			c.out.int32(int32(t))
		}
		c.out.finish()
		c.writeDescription(p.Columns, nil)
	case 'P':
		pt, err := c.lookupPortal(name)
		if err != nil {
			return err
		}
		c.writeDescription(pt.stmt.Columns, pt.formats)
	default:
		return protoErr("invalid DESCRIBE message subtype %d", kind)
	}
	return nil
}

func (c *conn) writeDescription(cols []session.Column, formats []int16) {
	if cols == nil {
		c.out.begin('n') // NoData
		c.out.finish()
		return
	}
	writeRowDescription(&c.out, cols, formats)
}

func (c *conn) handleExecute(body []byte) error {
	r := &msgReader{b: body}
	name := r.string()
	maxRows := int(r.int32())
	if err := r.end(); err != nil {
		return err
	}
	pt, err := c.lookupPortal(name)
	if err != nil {
		return err
	}
	if pt.stmt.Stmt == nil {
		c.out.begin('I')
		c.out.finish()
		return nil
	}
	if pt.res == nil {
		if c.sess.Status() == session.TxFailed && !isExitStmt(pt.stmt) {
			return errs.New(errs.InFailedSQLTransaction, "current transaction is aborted, commands ignored until end of transaction block")
		}
		ctx, done := c.stmtContext()
		res, err := c.sess.ExecPrepared(ctx, pt.stmt, pt.params)
		done()
		if err != nil {
			if name == "" {
				delete(c.portals, name)
			}
			return err
		}
		pt.res = res
		c.writeNotices(res.Notices)
		if res.Tag == "DISCARD ALL" {
			c.portals = map[string]*portal{name: pt}
		}
	}
	rows := pt.res.Rows[pt.pos:]
	if maxRows > 0 && len(rows) > maxRows {
		rows = rows[:maxRows]
	}
	if pt.res.Columns != nil {
		if err := c.writeRows(rows, pt.formats); err != nil {
			return err
		}
	}
	pt.pos += len(rows)
	if pt.pos < len(pt.res.Rows) {
		c.out.begin('s') // PortalSuspended
		c.out.finish()
		return nil
	}
	tag := pt.res.Tag
	if pt.done || (maxRows > 0 && strings.HasPrefix(tag, "SELECT ")) {
		// Re-execution of a completed portal or a fetch in chunks: the
		// tag counts the rows of this Execute, as in PostgreSQL.
		tag = "SELECT " + strconv.Itoa(len(rows))
		if !strings.HasPrefix(pt.res.Tag, "SELECT ") {
			tag = pt.res.Tag
		}
	}
	pt.done = true
	c.writeTag(tag)
	return nil
}

func (c *conn) handleClose(body []byte) error {
	r := &msgReader{b: body}
	kind := r.byte()
	name := r.string()
	if err := r.end(); err != nil {
		return err
	}
	switch kind {
	case 'S':
		c.sess.ClosePrepared(name)
	case 'P':
		delete(c.portals, name)
	default:
		return protoErr("invalid CLOSE message subtype %d", kind)
	}
	c.out.begin('3')
	c.out.finish()
	return nil
}
