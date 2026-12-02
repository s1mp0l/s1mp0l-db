// Package sqllogic runs sqllogictest-style test files against sessions of
// a database (package session).
//
// File format (a dialect of SQLite's sqllogictest, close to CockroachDB's
// and DuckDB's): records separated by blank lines, '#' comment lines.
//
//	statement ok
//	<SQL, one or more lines>
//
//	statement error [SQLSTATE] [regexp]
//	<SQL>                         -- must fail; a five-character code (e.g.
//	                              -- 23502) is compared with the SQLSTATE,
//	                              -- the regexp is matched against the message
//
//	statement notice <regexp>
//	<SQL>                         -- must succeed and raise a NOTICE or
//	                              -- WARNING matching the regexp
//
//	query <types> [nosort|rowsort|valuesort] [colnames]
//	<SQL>
//	----
//	<expected rows>
//
//	query error [SQLSTATE] [regexp]
//	<SQL>
//
// <types> has one letter per result column (I integer, R float, T text,
// B boolean, D timestamp; only the count is checked). Each result row is
// one line with values separated by single spaces; NULL is "NULL", the
// empty string "(empty)", other values use PostgreSQL's text output
// (booleans t / f). rowsort sorts the rows (both expected and actual),
// valuesort all values; colnames makes the first expected line the column
// names. The SQL of a record may hold several statements; for a query
// the last statement's rows are compared.
//
// Several sessions: "connection <name>" switches to the named session
// (created on first use; the initial one is "default"). A record preceded
// by a line "blocking" is expected to block (e.g. waiting for a row lock):
// the runner checks that it really waits for a lock (with a LockTracker;
// otherwise that it has not finished after a short while) and moves on;
// after each further record the runner lets woken blocked statements run
// to their end or their next lock wait before going on. Its outcome is checked against the record when its session is
// used next (or at the end of the file). "halt" ends the file.
package sqllogic

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/s1mp0l/s1mp0l-db/internal/errs"
	"github.com/s1mp0l/s1mp0l-db/internal/lock"
	"github.com/s1mp0l/s1mp0l-db/internal/sql/session"
	"github.com/s1mp0l/s1mp0l-db/internal/types"
)

// Record kinds.
const (
	kindStatement = "statement"
	kindQuery     = "query"
)

// Record is one test record.
type Record struct {
	File string
	Line int
	Conn string
	Kind string // "statement" or "query"
	// Expectations.
	ExpectError bool
	ErrCode     string
	ErrRegexp   *regexp.Regexp
	NoticeRe    *regexp.Regexp
	Types       string
	Sort        string // "", "nosort", "rowsort", "valuesort"
	ColNames    bool
	Expected    []string
	Blocking    bool

	SQL string
}

func (r *Record) pos() string { return fmt.Sprintf("%s:%d", r.File, r.Line) }

var codeRe = regexp.MustCompile(`^[0-9A-Z]{5}$`)

// Parse reads the records of a test file.
func Parse(path string) ([]*Record, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	var lines []string
	for sc.Scan() {
		lines = append(lines, strings.TrimRight(sc.Text(), "\r"))
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	var recs []*Record
	conn := "default"
	blocking := false
	i := 0
	for i < len(lines) {
		line := strings.TrimSpace(lines[i])
		if line == "" || strings.HasPrefix(line, "#") {
			i++
			continue
		}
		fields := strings.Fields(line)
		lineNo := i + 1
		i++
		switch fields[0] {
		case "halt":
			return recs, nil
		case "connection":
			if len(fields) != 2 {
				return nil, fmt.Errorf("%s:%d: connection needs a name", path, lineNo)
			}
			conn = fields[1]
			continue
		case "blocking":
			blocking = true
			continue
		case "hash-threshold", "skipif", "onlyif":
			continue
		case kindStatement, kindQuery:
		default:
			return nil, fmt.Errorf("%s:%d: unknown directive %q", path, lineNo, fields[0])
		}
		r := &Record{File: path, Line: lineNo, Conn: conn, Kind: fields[0], Blocking: blocking}
		blocking = false
		rest := strings.TrimSpace(line[len(fields[0]):])
		args := strings.Fields(rest)
		if len(args) == 0 {
			if r.Kind == kindQuery {
				return nil, fmt.Errorf("%s:%d: query needs column types", path, lineNo)
			}
			return nil, fmt.Errorf("%s:%d: statement needs ok, error or notice", path, lineNo)
		}
		switch {
		case args[0] == "error":
			r.ExpectError = true
			spec := strings.TrimSpace(strings.TrimPrefix(rest, "error"))
			if f := strings.Fields(spec); len(f) > 0 && codeRe.MatchString(f[0]) {
				r.ErrCode = f[0]
				spec = strings.TrimSpace(strings.TrimPrefix(spec, f[0]))
			}
			if spec != "" {
				re, err := regexp.Compile(spec)
				if err != nil {
					return nil, fmt.Errorf("%s:%d: %v", path, lineNo, err)
				}
				r.ErrRegexp = re
			}
		case r.Kind == kindStatement && args[0] == "ok":
		case r.Kind == kindStatement && args[0] == "notice":
			re, err := regexp.Compile(strings.TrimSpace(strings.TrimPrefix(rest, "notice")))
			if err != nil {
				return nil, fmt.Errorf("%s:%d: %v", path, lineNo, err)
			}
			r.NoticeRe = re
		case r.Kind == kindQuery:
			r.Types = args[0]
			for _, a := range args[1:] {
				switch a {
				case "nosort", "rowsort", "valuesort":
					r.Sort = a
				case "colnames":
					r.ColNames = true
				default:
					return nil, fmt.Errorf("%s:%d: unknown query option %q", path, lineNo, a)
				}
			}
		default:
			return nil, fmt.Errorf("%s:%d: bad record header %q", path, lineNo, line)
		}
		// SQL until a blank line or "----".
		var sql []string
		for i < len(lines) && strings.TrimSpace(lines[i]) != "" && lines[i] != "----" {
			sql = append(sql, lines[i])
			i++
		}
		r.SQL = strings.Join(sql, "\n")
		if r.SQL == "" {
			return nil, fmt.Errorf("%s:%d: record without SQL", path, lineNo)
		}
		if i < len(lines) && lines[i] == "----" {
			if r.Kind != kindQuery || r.ExpectError {
				return nil, fmt.Errorf("%s:%d: unexpected ---- (results) in a %s record", path, i+1, r.Kind)
			}
			i++
			for i < len(lines) && strings.TrimSpace(lines[i]) != "" {
				r.Expected = append(r.Expected, strings.TrimSpace(lines[i]))
				i++
			}
		}
		recs = append(recs, r)
	}
	return recs, nil
}

// ---------------------------------------------------------------------------
// Running

// outcome is the result of executing a record's SQL.
type outcome struct {
	results []*session.Result
	err     error
}

// conn is a session served by its own goroutine, so that a blocked
// statement does not block the runner.
type conn struct {
	sess    *session.Session
	reqs    chan string
	resps   chan outcome
	pending *Record  // a blocking record whose outcome is not checked yet
	out     *outcome // the pending record's outcome, if already received
}

// connKey is the context key under which a conn's statements run, so
// that a LockTracker can attribute lock waits to it.
type connKey struct{}

func newConn(db *session.DB) *conn {
	c := &conn{sess: db.NewSession(), reqs: make(chan string), resps: make(chan outcome, 1)}
	ctx := context.WithValue(context.Background(), connKey{}, c)
	go func() {
		for sql := range c.reqs {
			res, err := c.sess.Exec(ctx, sql)
			c.resps <- outcome{res, err}
		}
	}()
	return c
}

// finished reports (without blocking) whether the statement in flight on
// c has finished; its outcome is then in c.out.
func (c *conn) finished() bool {
	if c.out != nil {
		return true
	}
	select {
	case out := <-c.resps:
		c.out = &out
		return true
	default:
		return false
	}
}

// LockTracker is a lock manager (a txn.Locker) that records which runner
// connection each lock request comes from, so that the runner can tell
// when a statement really waits for a lock (see Runner). Open the
// database with it as catalog.Options.Txn.Locks. It changes nothing in
// the behaviour of the lock manager.
type LockTracker struct {
	*lock.Manager

	mu        sync.Mutex
	acquiring map[*conn]map[lock.Owner]int // requests in Acquire, by conn
}

// NewLockTracker returns a tracker around a new lock manager.
func NewLockTracker(opts lock.Options) *LockTracker {
	return &LockTracker{Manager: lock.NewManager(opts), acquiring: map[*conn]map[lock.Owner]int{}}
}

// Acquire is lock.Manager.Acquire, recording the request while it is in
// progress if it comes from a runner connection.
func (l *LockTracker) Acquire(ctx context.Context, owner lock.Owner, tag lock.Tag, mode lock.Mode) error {
	c, _ := ctx.Value(connKey{}).(*conn)
	if c == nil {
		return l.Manager.Acquire(ctx, owner, tag, mode)
	}
	l.mu.Lock()
	owners := l.acquiring[c]
	if owners == nil {
		owners = map[lock.Owner]int{}
		l.acquiring[c] = owners
	}
	owners[owner]++
	l.mu.Unlock()
	defer func() {
		l.mu.Lock()
		if owners[owner]--; owners[owner] == 0 {
			delete(owners, owner)
		}
		if len(owners) == 0 {
			delete(l.acquiring, c)
		}
		l.mu.Unlock()
	}()
	return l.Manager.Acquire(ctx, owner, tag, mode)
}

// waiting reports whether a statement of c is waiting in the lock
// manager's queue (as opposed to running or being granted a lock).
func (l *LockTracker) waiting(c *conn) bool {
	l.mu.Lock()
	owners := make([]lock.Owner, 0, len(l.acquiring[c]))
	for o := range l.acquiring[c] {
		owners = append(owners, o)
	}
	l.mu.Unlock()
	for _, o := range owners {
		if len(l.Manager.WaitsFor(o)) > 0 {
			return true
		}
	}
	return false
}

// Runner runs records against a database.
//
// If the database's lock manager is a LockTracker, blocking records are
// handled deterministically: a "blocking" statement must actually wait in
// the lock manager's queue (the runner polls for that, and fails if it
// finishes instead), and before each record (and at the end) the runner
// waits until every other pending blocking statement is either finished
// or waiting for a lock again. So after a statement that releases a lock
// (e.g. COMMIT), the woken statement runs to its end (or its next wait)
// before any other session proceeds, and a statement can never be
// mistaken for blocked while it is merely slow, whatever the scheduling.
// Without a tracker the runner falls back to timing: a blocking record
// must not finish within BlockDelay.
type Runner struct {
	DB *session.DB
	// Timeout bounds how long a non-blocking record may take, how long a
	// blocking record may take to reach its lock wait, and how long a
	// woken blocking record may run.
	Timeout time.Duration
	// BlockDelay is how long a blocking record must stay unfinished
	// (only without a LockTracker).
	BlockDelay time.Duration

	locks *LockTracker // nil: timing-based blocking
	conns map[string]*conn
}

// NewRunner returns a runner for db.
func NewRunner(db *session.DB) *Runner {
	lt, _ := db.Catalog().Manager().Locks().(*LockTracker)
	return &Runner{DB: db, Timeout: 30 * time.Second, BlockDelay: 100 * time.Millisecond, locks: lt, conns: map[string]*conn{}}
}

func (r *Runner) conn(name string) *conn {
	c := r.conns[name]
	if c == nil {
		c = newConn(r.DB)
		r.conns[name] = c
	}
	return c
}

// Close waits for pending statements and closes all sessions. It returns
// the failures of pending blocking records.
func (r *Runner) Close() []error {
	var errsOut []error
	for _, c := range r.conns {
		if err := r.settle(c); err != nil {
			errsOut = append(errsOut, err)
		}
	}
	for _, c := range r.conns {
		close(c.reqs)
		if err := c.sess.Close(); err != nil {
			errsOut = append(errsOut, err)
		}
	}
	r.conns = map[string]*conn{}
	return errsOut
}

// settle waits for the pending blocking record of c, if any, and checks
// its outcome.
func (r *Runner) settle(c *conn) error {
	rec := c.pending
	if rec == nil {
		return nil
	}
	c.pending = nil
	if out := c.out; out != nil {
		c.out = nil
		return check(rec, *out)
	}
	select {
	case out := <-c.resps:
		return check(rec, out)
	case <-time.After(r.Timeout):
		return fmt.Errorf("%s: blocking statement did not finish within %v", rec.pos(), r.Timeout)
	}
}

// quiesce waits until the pending blocking statement of every connection
// is finished or waiting for a lock (only with a LockTracker).
func (r *Runner) quiesce() error {
	if r.locks == nil {
		return nil
	}
	for _, c := range r.conns {
		if c.pending == nil {
			continue
		}
		deadline := time.Now().Add(r.Timeout)
		for !c.finished() && !r.locks.waiting(c) {
			if time.Now().After(deadline) {
				return fmt.Errorf("%s: blocking statement neither finished nor waited for a lock within %v after being woken",
					c.pending.pos(), r.Timeout)
			}
			time.Sleep(100 * time.Microsecond)
		}
	}
	return nil
}

// Run executes one record and returns an error describing a mismatch.
func (r *Runner) Run(rec *Record) error {
	c := r.conn(rec.Conn)
	if err := r.settle(c); err != nil {
		return err
	}
	if err := r.quiesce(); err != nil {
		return err
	}
	c.reqs <- rec.SQL
	if rec.Blocking {
		return r.runBlocking(c, rec)
	}
	select {
	case out := <-c.resps:
		return check(rec, out)
	case <-time.After(r.Timeout):
		// The session is stuck; abandon it.
		delete(r.conns, rec.Conn)
		return fmt.Errorf("%s: statement did not finish within %v (blocked?)", rec.pos(), r.Timeout)
	}
}

// runBlocking waits until the blocking record just sent to c waits for a
// lock (or, without a LockTracker, has not finished within BlockDelay)
// and leaves it pending.
func (r *Runner) runBlocking(c *conn, rec *Record) error {
	blockedErr := func(out outcome) error {
		if err := check(rec, out); err != nil {
			return err
		}
		return fmt.Errorf("%s: statement was expected to block but finished", rec.pos())
	}
	if r.locks == nil {
		select {
		case out := <-c.resps:
			return blockedErr(out)
		case <-time.After(r.BlockDelay):
			c.pending = rec
			return nil
		}
	}
	deadline := time.Now().Add(r.Timeout)
	for {
		if c.finished() {
			out := *c.out
			c.out = nil
			return blockedErr(out)
		}
		if r.locks.waiting(c) {
			c.pending = rec
			return nil
		}
		if time.Now().After(deadline) {
			delete(r.conns, rec.Conn)
			return fmt.Errorf("%s: blocking statement neither finished nor waited for a lock within %v", rec.pos(), r.Timeout)
		}
		time.Sleep(100 * time.Microsecond)
	}
}

// RunFile runs all records of a file in a fresh set of sessions and
// returns the mismatches.
func (r *Runner) RunFile(path string) []error {
	recs, err := Parse(path)
	if err != nil {
		return []error{err}
	}
	var failures []error
	for _, rec := range recs {
		if err := r.Run(rec); err != nil {
			failures = append(failures, err)
		}
	}
	return append(failures, r.Close()...)
}

func errorText(err error) string {
	return fmt.Sprintf("%s: %v", errs.CodeOf(err), err)
}

func check(rec *Record, out outcome) error {
	if rec.ExpectError {
		if out.err == nil {
			return fmt.Errorf("%s: expected error, statement succeeded\n%s", rec.pos(), rec.SQL)
		}
		if rec.ErrCode != "" && string(errs.CodeOf(out.err)) != rec.ErrCode {
			return fmt.Errorf("%s: expected error %s, got %s\n%s", rec.pos(), rec.ErrCode, errorText(out.err), rec.SQL)
		}
		if rec.ErrRegexp != nil && !rec.ErrRegexp.MatchString(out.err.Error()) {
			return fmt.Errorf("%s: error %q does not match %q\n%s", rec.pos(), errorText(out.err), rec.ErrRegexp, rec.SQL)
		}
		return nil
	}
	if out.err != nil {
		return fmt.Errorf("%s: unexpected error %s\n%s", rec.pos(), errorText(out.err), rec.SQL)
	}
	if rec.NoticeRe != nil {
		var all []string
		for _, res := range out.results {
			for _, n := range res.Notices {
				all = append(all, n.Severity+": "+n.Message)
				if rec.NoticeRe.MatchString(n.Message) {
					return nil
				}
			}
		}
		return fmt.Errorf("%s: no notice matching %q (got %q)\n%s", rec.pos(), rec.NoticeRe, all, rec.SQL)
	}
	if rec.Kind != kindQuery {
		return nil
	}
	if len(out.results) == 0 {
		return fmt.Errorf("%s: query returned no result\n%s", rec.pos(), rec.SQL)
	}
	res := out.results[len(out.results)-1]
	if !res.ReturnsRows() {
		return fmt.Errorf("%s: statement returned no rows (tag %s)\n%s", rec.pos(), res.Tag, rec.SQL)
	}
	if len(res.Columns) != len(rec.Types) {
		return fmt.Errorf("%s: expected %d columns (%s), got %d\n%s", rec.pos(), len(rec.Types), rec.Types, len(res.Columns), rec.SQL)
	}
	var got []string
	for _, row := range res.Rows {
		got = append(got, strings.TrimSpace(formatRow(row)))
	}
	want := append([]string(nil), rec.Expected...)
	var header string
	if rec.ColNames {
		names := make([]string, len(res.Columns))
		for i, c := range res.Columns {
			names[i] = c.Name
		}
		header = strings.Join(names, " ")
		if len(want) == 0 {
			return fmt.Errorf("%s: colnames given but no expected header line", rec.pos())
		}
		if want[0] != header {
			return fmt.Errorf("%s: column names: expected %q, got %q\n%s", rec.pos(), want[0], header, rec.SQL)
		}
		want = want[1:]
	}
	switch rec.Sort {
	case "rowsort":
		sort.Strings(got)
		sort.Strings(want)
	case "valuesort":
		got = sortedValues(got)
		want = sortedValues(want)
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		return fmt.Errorf("%s: result mismatch\n%s\n--- expected\n%s\n--- got\n%s", rec.pos(), rec.SQL,
			strings.Join(want, "\n"), strings.Join(got, "\n"))
	}
	return nil
}

func sortedValues(rows []string) []string {
	var vals []string
	for _, r := range rows {
		vals = append(vals, strings.Fields(r)...)
	}
	sort.Strings(vals)
	return vals
}

// FormatValue renders a datum as in expected results.
func FormatValue(d types.Datum) string {
	if d.IsNull() {
		return "NULL"
	}
	s := types.Format(d)
	if s == "" {
		return "(empty)"
	}
	return s
}

func formatRow(row []types.Datum) string {
	parts := make([]string, len(row))
	for i, d := range row {
		parts[i] = FormatValue(d)
	}
	return strings.Join(parts, " ")
}
