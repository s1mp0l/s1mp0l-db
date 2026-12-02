// Command s1mp0l is the embedded SQL shell: it opens (creating or
// crash-recovering) a database directory in-process and runs SQL with a
// psql-like interface.
//
// Usage:
//
//	s1mp0l [-D datadir]                 interactive shell (reads stdin)
//	s1mp0l [-D datadir] -c "SQL"        run the statements and exit
//	s1mp0l [-D datadir] -f file.sql     run a script file and exit
//
// Statements end with ';' and may span lines. Meta-commands (at the start
// of a line): \q quit, \dt list tables, \d [table] describe, \? help.
// Results are printed like psql's aligned format, errors as
// "ERROR:  <SQLSTATE>: message" (psql's verbose style). With -c and -f the
// exit status is 1 if a statement failed (psql exits 0 unless
// ON_ERROR_STOP; -c stops at the first error like psql).
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/s1mp0l/s1mp0l-db/internal/catalog"
	"github.com/s1mp0l/s1mp0l-db/internal/errs"
	"github.com/s1mp0l/s1mp0l-db/internal/sql/parser"
	"github.com/s1mp0l/s1mp0l-db/internal/sql/session"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/vfs"
	"github.com/s1mp0l/s1mp0l-db/internal/types"
)

func main() {
	dir := flag.String("D", "s1mp0l-data", "data directory (created if missing)")
	command := flag.String("c", "", "run the given SQL and exit")
	file := flag.String("f", "", "run the SQL script file and exit")
	flag.Parse()
	os.Exit(run(*dir, *command, *file))
}

func run(dir, command, file string) int {
	db, err := session.Open(vfs.NewOS(), dir, catalog.Options{})
	if err != nil {
		fmt.Fprintln(os.Stderr, "s1mp0l: cannot open database:", err)
		return 2
	}
	sh := &shell{db: db, sess: db.NewSession(), out: bufio.NewWriter(os.Stdout), errw: os.Stderr}
	status := 0
	switch {
	case command != "":
		if !sh.runScript(command, true) {
			status = 1
		}
	case file != "":
		data, err := os.ReadFile(file)
		if err != nil {
			fmt.Fprintln(os.Stderr, "s1mp0l:", err)
			status = 1
			break
		}
		if !sh.runScript(string(data), false) {
			status = 1
		}
	default:
		sh.interactive(os.Stdin)
	}
	sh.out.Flush()
	if err := sh.sess.Close(); err != nil {
		fmt.Fprintln(os.Stderr, "s1mp0l:", err)
	}
	if err := db.Close(); err != nil {
		fmt.Fprintln(os.Stderr, "s1mp0l: shutdown:", err)
		return 2
	}
	return status
}

type shell struct {
	db   *session.DB
	sess *session.Session
	out  *bufio.Writer
	errw io.Writer
	quit bool

	mu     sync.Mutex
	cancel context.CancelFunc // cancels the running statement (Ctrl-C)
}

// runScript runs all statements and meta-commands of a script; it
// returns false if one failed. stopOnError stops at the first failure.
func (sh *shell) runScript(src string, stopOnError bool) bool {
	ok := true
	var buf strings.Builder
	for _, line := range strings.SplitAfter(src, "\n") {
		stmts, rest, meta := splitInput(buf.String() + line)
		buf.Reset()
		buf.WriteString(rest)
		for _, s := range stmts {
			if !sh.execute(s) {
				ok = false
				if stopOnError {
					return false
				}
			}
		}
		if meta != "" {
			if !sh.meta(meta) {
				ok = false
			}
			if sh.quit {
				return ok
			}
		}
	}
	if strings.TrimSpace(buf.String()) != "" {
		if !sh.execute(buf.String()) {
			ok = false
		}
	}
	return ok
}

func isTerminal(f *os.File) bool {
	st, err := f.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}

func (sh *shell) prompt(continuation bool) string {
	c := '='
	if continuation {
		c = '-'
	}
	switch sh.sess.Status() {
	case session.TxInBlock:
		return fmt.Sprintf("s1mp0l%c*> ", c)
	case session.TxFailed:
		return fmt.Sprintf("s1mp0l%c!> ", c)
	}
	return fmt.Sprintf("s1mp0l%c> ", c)
}

func (sh *shell) interactive(in *os.File) {
	tty := isTerminal(in)
	if tty {
		fmt.Fprintln(sh.out, `s1mp0l embedded shell. Type \? for help, \q to quit.`)
	}
	// Ctrl-C cancels the running statement instead of killing the shell.
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt)
	defer signal.Stop(sig)
	go func() {
		for range sig {
			sh.cancelMu()
		}
	}()
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	var buf strings.Builder
	for {
		if tty {
			fmt.Fprint(sh.out, sh.prompt(strings.TrimSpace(buf.String()) != ""))
		}
		sh.out.Flush()
		if !sc.Scan() {
			break
		}
		stmts, rest, meta := splitInput(buf.String() + sc.Text() + "\n")
		buf.Reset()
		buf.WriteString(rest)
		for _, s := range stmts {
			sh.execute(s)
		}
		if meta != "" {
			sh.meta(meta)
			if sh.quit {
				return
			}
		}
	}
	if strings.TrimSpace(buf.String()) != "" {
		sh.execute(buf.String())
	}
}

func (sh *shell) cancelMu() {
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if sh.cancel != nil {
		sh.cancel()
	}
}

// execute runs one statement (text ending with ';') and prints its
// results; it returns false on error.
func (sh *shell) execute(sql string) bool {
	ctx, cancel := context.WithCancel(context.Background())
	sh.mu.Lock()
	sh.cancel = cancel
	sh.mu.Unlock()
	defer func() {
		sh.mu.Lock()
		sh.cancel = nil
		sh.mu.Unlock()
		cancel()
	}()
	results, err := sh.sess.Exec(ctx, sql)
	for _, r := range results {
		sh.printResult(r)
	}
	if err != nil {
		sh.printError(sql, err)
		return false
	}
	return true
}

func (sh *shell) printError(sql string, err error) {
	sh.out.Flush()
	fmt.Fprintf(sh.errw, "ERROR:  %s: %s\n", errs.CodeOf(err), err.Error())
	var pe *parser.Error
	if errors.As(err, &pe) {
		line, col := pe.LineCol(sql)
		lines := strings.Split(sql, "\n")
		if line-1 < len(lines) {
			prefix := fmt.Sprintf("LINE %d: ", line)
			fmt.Fprintf(sh.errw, "%s%s\n%s^\n", prefix, lines[line-1], strings.Repeat(" ", len(prefix)+col-1))
		}
	}
	var e *errs.Error
	if errors.As(err, &e) && e.Detail != "" {
		fmt.Fprintf(sh.errw, "DETAIL:  %s\n", e.Detail)
	}
}

func (sh *shell) printNotices(r *session.Result) {
	if len(r.Notices) == 0 {
		return
	}
	sh.out.Flush()
	for _, n := range r.Notices {
		fmt.Fprintf(sh.errw, "%s:  %s\n", n.Severity, n.Message)
	}
}

func (sh *shell) printResult(r *session.Result) {
	sh.printNotices(r)
	if !r.ReturnsRows() {
		fmt.Fprintln(sh.out, r.Tag)
		return
	}
	cells := make([][]string, len(r.Rows))
	for i, row := range r.Rows {
		cells[i] = make([]string, len(row))
		for j, d := range row {
			if !d.IsNull() {
				cells[i][j] = types.Format(d)
			}
		}
	}
	names := make([]string, len(r.Columns))
	right := make([]bool, len(r.Columns))
	for i, c := range r.Columns {
		names[i] = c.Name
		right[i] = c.Type.IsNumeric()
	}
	printTable(sh.out, "", names, right, cells)
	if n := len(r.Rows); n == 1 {
		fmt.Fprintln(sh.out, "(1 row)")
	} else {
		fmt.Fprintf(sh.out, "(%d rows)\n", n)
	}
	if strings.HasPrefix(r.Tag, "INSERT") || strings.HasPrefix(r.Tag, "UPDATE") || strings.HasPrefix(r.Tag, "DELETE") {
		fmt.Fprintln(sh.out)
		fmt.Fprintln(sh.out, r.Tag)
	}
	fmt.Fprintln(sh.out)
}

// printTable prints an aligned table like psql (title centered above).
func printTable(w io.Writer, title string, names []string, right []bool, cells [][]string) {
	width := make([]int, len(names))
	for i, n := range names {
		width[i] = utf8.RuneCountInString(n)
	}
	for _, row := range cells {
		for i, c := range row {
			width[i] = max(width[i], utf8.RuneCountInString(c))
		}
	}
	total := 0
	for _, wd := range width {
		total += wd + 3
	}
	total--
	if title != "" {
		pad := max(0, (total-utf8.RuneCountInString(title))/2)
		fmt.Fprintf(w, "%s%s\n", strings.Repeat(" ", pad), title)
	}
	var b strings.Builder
	for i, n := range names {
		if i > 0 {
			b.WriteString("|")
		}
		l := width[i] - utf8.RuneCountInString(n)
		b.WriteString(" " + strings.Repeat(" ", l/2) + n + strings.Repeat(" ", l-l/2) + " ")
	}
	fmt.Fprintln(w, strings.TrimRight(b.String(), " "))
	b.Reset()
	for i := range names {
		if i > 0 {
			b.WriteString("+")
		}
		b.WriteString(strings.Repeat("-", width[i]+2))
	}
	fmt.Fprintln(w, b.String())
	for _, row := range cells {
		b.Reset()
		for i, c := range row {
			if i > 0 {
				b.WriteString("|")
			}
			pad := strings.Repeat(" ", width[i]-utf8.RuneCountInString(c))
			if right[i] {
				b.WriteString(" " + pad + c + " ")
			} else {
				b.WriteString(" " + c + pad + " ")
			}
		}
		fmt.Fprintln(w, strings.TrimRight(b.String(), " "))
	}
}
