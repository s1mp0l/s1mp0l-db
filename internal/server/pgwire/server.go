// Package pgwire is the network server: it speaks the PostgreSQL
// frontend/backend protocol version 3 over TCP (or Unix sockets), so that
// psql, pgx, libpq and other PostgreSQL clients can use the database.
//
// Each connection runs one session.Session in its own goroutine.
//
// # Startup
//
// SSLRequest and GSSENCRequest are declined ('N'); the client continues
// without encryption. A StartupMessage names the user, the database
// (default: the user name; it must be "postgres" — the only database —
// or Config.Database, else 3D000) and optional settings, including
// "options" with -c name=value switches; settings become the session
// defaults that RESET restores. Protocol 3.x minor versions above 0 and
// "_pq_." options are answered with NegotiateProtocolVersion.
// Authentication is trust by default; Config.Auth selects clear-text
// password, MD5 or SCRAM-SHA-256 against Config.Users. After
// AuthenticationOk the server reports ParameterStatus for the GUC_REPORT
// settings (server_version, server_encoding, client_encoding, DateStyle,
// TimeZone, integer_datetimes, standard_conforming_strings,
// application_name, IntervalStyle, is_superuser, ...), sends
// BackendKeyData and ReadyForQuery. Settings changed later (e.g. SET
// application_name) are reported again before the next ReadyForQuery.
//
// # Queries
//
// Simple query (Query): the string runs through session.ExecSimple — all
// statements in one implicit transaction, as PostgreSQL does — with
// RowDescription, DataRow (text format), CommandComplete,
// EmptyQueryResponse, NoticeResponse and ErrorResponse (fields S, V, C,
// M, D and P for syntax errors), then ReadyForQuery with the transaction
// status.
//
// Extended query: Parse (named and unnamed statements, parameter type
// OIDs with 0 meaning "infer"), Bind (text and binary parameters and
// results), Describe (ParameterDescription + RowDescription or NoData),
// Execute (with a row limit: PortalSuspended; portals are materialized
// on their first Execute), Close, Sync and Flush. Messages up to Sync run
// in one implicit transaction; after an error everything up to Sync is
// skipped. Portals are dropped when the transaction ends.
//
// # Cancellation and shutdown
//
// Every connection gets a process ID and secret key (BackendKeyData). A
// CancelRequest with a matching pair cancels the connection's running
// statement, which fails with 57014. Server.Shutdown closes the
// listeners, cancels running statements and ends every session with FATAL
// 57P01 (rolling back open transactions). Config.MaxConnections limits
// the number of sessions (53300).
//
// Not supported: SSL/GSS encryption, COPY, the function-call protocol,
// replication connections, protocol 3.2 (longer cancel keys).
package pgwire

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"io"
	"log"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/s1mp0l/s1mp0l-db/internal/sql/session"
)

// Config configures a Server.
type Config struct {
	// DB is the database the sessions use.
	DB *session.DB
	// Database is an additional database name clients may connect to
	// (besides "postgres"); it names the same database.
	Database string
	// MaxConnections limits concurrent sessions (default 100).
	MaxConnections int
	// Auth is the authentication method (default AuthTrust).
	Auth AuthMethod
	// Users maps user names to passwords for the password methods.
	Users map[string]string
	// Logger receives connection-level errors; nil discards them.
	Logger *log.Logger
}

// Server accepts PostgreSQL protocol connections.
type Server struct {
	cfg Config

	ctx    context.Context // canceled by Shutdown
	cancel context.CancelFunc

	mu        sync.Mutex
	listeners map[net.Listener]struct{}
	all       map[*conn]struct{} // every open connection
	conns     map[uint32]*conn   // by process ID (registered at startup)
	sessions  int                // connections past the startup phase
	nextPID   uint32
	closing   bool
	wg        sync.WaitGroup
}

// ErrServerClosed is returned by Serve after Shutdown.
var ErrServerClosed = errors.New("pgwire: server closed")

// NewServer returns a server for cfg.
func NewServer(cfg Config) *Server {
	if cfg.MaxConnections <= 0 {
		cfg.MaxConnections = 100
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Server{cfg: cfg, ctx: ctx, cancel: cancel, listeners: map[net.Listener]struct{}{},
		all: map[*conn]struct{}{}, conns: map[uint32]*conn{}, nextPID: 1000}
}

func (s *Server) logf(format string, args ...any) {
	if s.cfg.Logger != nil {
		s.cfg.Logger.Printf(format, args...)
	}
}

// Serve accepts connections on l until Shutdown (returning
// ErrServerClosed) or an accept error.
func (s *Server) Serve(l net.Listener) error {
	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		l.Close()
		return ErrServerClosed
	}
	s.listeners[l] = struct{}{}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.listeners, l)
		s.mu.Unlock()
	}()
	var delay time.Duration
	for {
		nc, err := l.Accept()
		if err != nil {
			s.mu.Lock()
			closing := s.closing
			s.mu.Unlock()
			if closing {
				return ErrServerClosed
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				delay = min(max(2*delay, 5*time.Millisecond), time.Second)
				time.Sleep(delay)
				continue
			}
			return err
		}
		delay = 0
		c := newConn(s, nc)
		s.mu.Lock()
		if s.closing {
			s.mu.Unlock()
			nc.Close()
			return ErrServerClosed
		}
		s.all[c] = struct{}{}
		s.wg.Add(1)
		s.mu.Unlock()
		go func() {
			defer s.wg.Done()
			defer func() {
				s.mu.Lock()
				delete(s.all, c)
				s.mu.Unlock()
			}()
			c.serve()
		}()
	}
}

// Shutdown stops the server: it closes the listeners, cancels running
// statements, terminates every session (FATAL 57P01; open transactions
// roll back) and waits for the connections to finish or ctx to end, in
// which case the remaining network connections are closed forcibly. The
// database is not closed.
func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	s.closing = true
	for l := range s.listeners {
		l.Close()
	}
	// Every connection, including those still in the startup phase.
	conns := make([]*conn, 0, len(s.all))
	for c := range s.all {
		conns = append(conns, c)
	}
	s.mu.Unlock()
	// Mark every connection terminating before canceling s.ctx (the
	// parent of all statement contexts): otherwise a canceled statement
	// could be reported as an ERROR 57014 (as for a cancel request) before
	// terminate sets the flag, instead of the FATAL 57P01.
	for _, c := range conns {
		c.terminating.Store(true)
	}
	s.cancel()
	for _, c := range conns {
		c.terminate()
	}
	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		s.mu.Lock()
		for c := range s.all {
			c.nc.Close()
		}
		s.mu.Unlock()
		<-done
		return ctx.Err()
	}
}

// register assigns a process ID and secret key to c.
func (s *Server) register(c *conn) {
	var key [4]byte
	_, _ = rand.Read(key[:])
	c.secret = binary.BigEndian.Uint32(key[:])
	s.mu.Lock()
	defer s.mu.Unlock()
	for {
		s.nextPID++
		if s.nextPID == 0 {
			s.nextPID = 1
		}
		if _, ok := s.conns[s.nextPID]; !ok {
			break
		}
	}
	c.pid = s.nextPID
	s.conns[c.pid] = c
}

func (s *Server) unregister(c *conn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conns[c.pid] == c {
		delete(s.conns, c.pid)
	}
	if c.counted {
		s.sessions--
	}
}

// admit counts c as a session unless the limit is reached or the server
// is shutting down.
func (s *Server) admit(c *conn) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing {
		return fatalErr(codeAdminShutdown, "the database system is shutting down")
	}
	if s.sessions >= s.cfg.MaxConnections {
		return fatalErr(codeTooManyConnections, "sorry, too many clients already")
	}
	s.sessions++
	c.counted = true
	return nil
}

// cancelRequest cancels the running statement of the connection with the
// given process ID if the secret key matches.
func (s *Server) cancelRequest(pid, secret uint32) {
	s.mu.Lock()
	c := s.conns[pid]
	s.mu.Unlock()
	if c != nil && c.secret == secret {
		c.cancelRunning()
	}
}

// NumSessions returns the number of connected sessions.
func (s *Server) NumSessions() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessions
}

// conn is one client connection.
type conn struct {
	srv *Server
	nc  net.Conn
	rd  io.Reader
	out msgWriter

	pid, secret uint32
	counted     bool

	user, database string
	sess           *session.Session
	reported       map[string]string // ParameterStatus values sent

	stmtMu      sync.Mutex
	stmtCancel  context.CancelFunc // of the running statement; nil if idle
	terminating atomic.Bool

	portals        map[string]*portal
	extended       bool // in an extended-protocol batch (implicit mode)
	ignoreTillSync bool
}
