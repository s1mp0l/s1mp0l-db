package pgwire_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/s1mp0l/s1mp0l-db/internal/catalog"
	"github.com/s1mp0l/s1mp0l-db/internal/lock"
	"github.com/s1mp0l/s1mp0l-db/internal/server/pgwire"
	"github.com/s1mp0l/s1mp0l-db/internal/sql/session"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/vfs"
)

// testServer is a server on a loopback port over an in-memory database.
type testServer struct {
	t    testing.TB
	fs   vfs.FS
	db   *session.DB
	srv  *pgwire.Server
	addr string
	done chan error
}

func startServer(t testing.TB, cfg pgwire.Config) *testServer {
	t.Helper()
	ts := &testServer{t: t, fs: vfs.NewMem()}
	ts.start(cfg)
	t.Cleanup(ts.stop)
	return ts
}

func (ts *testServer) start(cfg pgwire.Config) {
	ts.t.Helper()
	db, err := session.Open(ts.fs, "/db", catalog.Options{})
	if err != nil {
		ts.t.Fatal(err)
	}
	cfg.DB = db
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		ts.t.Fatal(err)
	}
	ts.db, ts.srv, ts.addr, ts.done = db, pgwire.NewServer(cfg), l.Addr().String(), make(chan error, 1)
	go func() { ts.done <- ts.srv.Serve(l) }()
}

// stop shuts the server down and closes the database.
func (ts *testServer) stop() {
	if ts.srv == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := ts.srv.Shutdown(ctx); err != nil {
		ts.t.Errorf("shutdown: %v", err)
	}
	if err := <-ts.done; err != pgwire.ErrServerClosed {
		ts.t.Errorf("Serve: %v", err)
	}
	if err := ts.db.Close(); err != nil {
		ts.t.Errorf("close db: %v", err)
	}
	ts.srv = nil
}

func (ts *testServer) connString(extra string) string {
	host, port, _ := net.SplitHostPort(ts.addr)
	return fmt.Sprintf("host=%s port=%s user=tester database=postgres sslmode=disable %s", host, port, extra)
}

func (ts *testServer) connect(extra string, mode ...pgx.QueryExecMode) *pgx.Conn {
	ts.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cfg, err := pgx.ParseConfig(ts.connString(extra))
	if err != nil {
		ts.t.Fatal(err)
	}
	if len(mode) > 0 {
		cfg.DefaultQueryExecMode = mode[0]
	}
	c, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		ts.t.Fatal(err)
	}
	ts.t.Cleanup(func() { c.Close(context.Background()) })
	return c
}

func pgErr(err error) *pgconn.PgError {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return pe
	}
	return nil
}

// wantCode fails the test unless err carries SQLSTATE code.
func wantCode(t testing.TB, err error, code string) *pgconn.PgError {
	t.Helper()
	pe := pgErr(err)
	if pe == nil || pe.Code != code {
		t.Fatalf("got error %v, want SQLSTATE %s", err, code)
	}
	return pe
}

var allModes = []pgx.QueryExecMode{
	pgx.QueryExecModeCacheStatement, pgx.QueryExecModeCacheDescribe, pgx.QueryExecModeDescribeExec,
	pgx.QueryExecModeExec, pgx.QueryExecModeSimpleProtocol,
}

// waitLockWaiters waits until at least n lock requests are queued in the
// lock manager (a session really is blocked, not just about to block).
func (ts *testServer) waitLockWaiters(n int) {
	ts.t.Helper()
	locks := ts.db.Catalog().Manager().Locks().(*lock.Manager)
	deadline := time.Now().Add(30 * time.Second)
	for {
		dump := locks.Dump()
		if strings.Count(dump, "waiting[") >= n {
			return
		}
		if time.Now().After(deadline) {
			ts.t.Fatalf("fewer than %d lock waiters:\n%s", n, dump)
		}
		time.Sleep(time.Millisecond)
	}
}
