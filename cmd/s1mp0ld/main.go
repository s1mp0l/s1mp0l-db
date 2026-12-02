// Command s1mp0ld is the database server. It opens (creating, or
// recovering after a crash) the database in a data directory and serves
// it over the PostgreSQL wire protocol, so psql, pgx and other PostgreSQL
// clients can connect.
//
// Usage:
//
//	s1mp0ld [-D datadir] [-listen 127.0.0.1:5432] [-unix /tmp] [-max-connections 100]
//	        [-auth trust|password|md5|scram-sha-256 -users user:password,...]
//
// The database is called "postgres": psql -h 127.0.0.1 -p 5432 -U any -d postgres.
// SIGINT or SIGTERM shut the server down: listeners close, sessions end
// (open transactions roll back), a checkpoint is written and the database
// is closed. A second signal exits immediately (crash recovery runs on the
// next start).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/s1mp0l/s1mp0l-db/internal/catalog"
	"github.com/s1mp0l/s1mp0l-db/internal/server/pgwire"
	"github.com/s1mp0l/s1mp0l-db/internal/sql/session"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/vfs"
)

func main() {
	dir := flag.String("D", "s1mp0l-data", "data directory (created if missing)")
	listen := flag.String("listen", "127.0.0.1:5432", "TCP address to listen on (empty: none)")
	unixDir := flag.String("unix", "", "directory for a Unix-domain socket .s.PGSQL.<port> (empty: none)")
	maxConns := flag.Int("max-connections", 100, "maximum number of concurrent sessions")
	auth := flag.String("auth", "trust", "authentication method: trust, password, md5 or scram-sha-256")
	users := flag.String("users", "", "comma-separated user:password list for password authentication")
	flag.Parse()
	if err := run(*dir, *listen, *unixDir, *maxConns, pgwire.AuthMethod(*auth), *users); err != nil {
		fmt.Fprintln(os.Stderr, "s1mp0ld:", err)
		os.Exit(1)
	}
}

func run(dir, listen, unixDir string, maxConns int, auth pgwire.AuthMethod, users string) (err error) {
	switch auth {
	case pgwire.AuthTrust, pgwire.AuthPassword, pgwire.AuthMD5, pgwire.AuthSCRAM:
	default:
		return fmt.Errorf("unknown authentication method %q", auth)
	}
	userMap := map[string]string{}
	for _, u := range strings.Split(users, ",") {
		if u == "" {
			continue
		}
		name, pw, ok := strings.Cut(u, ":")
		if !ok {
			return fmt.Errorf("invalid -users entry %q (want user:password)", u)
		}
		userMap[name] = pw
	}
	if listen == "" && unixDir == "" {
		return errors.New("nothing to listen on (-listen and -unix are empty)")
	}

	logger := log.New(os.Stderr, "s1mp0ld: ", log.LstdFlags)
	db, err := session.Open(vfs.NewOS(), dir, catalog.Options{})
	if err != nil {
		return err
	}
	defer func() {
		logger.Print("checkpointing and closing the database")
		err = errors.Join(err, db.Close())
	}()

	srv := pgwire.NewServer(pgwire.Config{DB: db, MaxConnections: maxConns, Auth: auth, Users: userMap, Logger: logger})
	var listeners []net.Listener
	port := "5432"
	if listen != "" {
		l, err := net.Listen("tcp", listen)
		if err != nil {
			return err
		}
		listeners = append(listeners, l)
		if _, p, err := net.SplitHostPort(l.Addr().String()); err == nil {
			port = p
		}
	}
	if unixDir != "" {
		path := filepath.Join(unixDir, ".s.PGSQL."+port)
		_ = os.Remove(path) // a stale socket from a crashed server
		l, err := net.Listen("unix", path)
		if err != nil {
			for _, l := range listeners {
				l.Close()
			}
			return err
		}
		listeners = append(listeners, l)
	}

	errc := make(chan error, len(listeners))
	for _, l := range listeners {
		logger.Printf("listening on %s %s (data directory %s)", l.Addr().Network(), l.Addr(), dir)
		go func(l net.Listener) { errc <- srv.Serve(l) }(l)
	}

	sigs := make(chan os.Signal, 2)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM)
	var serveErr error
	select {
	case s := <-sigs:
		logger.Printf("received %v, shutting down", s)
	case serveErr = <-errc:
		logger.Printf("listener failed: %v; shutting down", serveErr)
	}
	go func() {
		<-sigs
		logger.Print("second signal, exiting immediately")
		os.Exit(1)
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		logger.Printf("shutdown: %v", err)
	}
	return serveErr
}
