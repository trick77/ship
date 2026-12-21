package pgtest

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"testing"
)

// fakeServer records every statement; the real Postgres behaviour is the consumers' gates' (noergler's store).
type fakeServer struct {
	mu   sync.Mutex
	log  []string
	fail string // a statement containing this fails
}

func (f *fakeServer) Open(string) (driver.Conn, error) { return fakeConn{f}, nil }

func (f *fakeServer) statements() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.log...)
}

type fakeConn struct{ f *fakeServer }

func (fakeConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("prepare unsupported") }
func (fakeConn) Close() error                        { return nil }
func (fakeConn) Begin() (driver.Tx, error)           { return nil, errors.New("no transactions") }

func (c fakeConn) ExecContext(_ context.Context, q string, _ []driver.NamedValue) (driver.Result, error) {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	if c.f.fail != "" && strings.Contains(q, c.f.fail) {
		return nil, errors.New("refused")
	}
	c.f.log = append(c.f.log, q)
	return driver.RowsAffected(0), nil
}

// newServer registers a fresh fake driver: the admin connection is cached per driver and DSN.
func newServer(t *testing.T) (string, *fakeServer) {
	name := fmt.Sprintf("pgtestfake_%s_%d", t.Name(), seq.Add(1)) // -count runs register again
	f := &fakeServer{}
	sql.Register(name, f)
	t.Setenv(EnvDSN, "postgres://u:p@db:5432/postgres?sslmode=disable")
	return name, f
}

// stubTB records Fatalf instead of failing the real test, and runs its cleanups on demand.
type stubTB struct {
	testing.TB
	fatal    string
	cleanups []func()
}

func (s *stubTB) Helper()          {}
func (s *stubTB) Cleanup(f func()) { s.cleanups = append(s.cleanups, f) }
func (s *stubTB) Skip(...any)      { s.fatal = "skip"; runtime.Goexit() }
func (s *stubTB) Fatalf(f string, _ ...any) {
	s.fatal = f
	runtime.Goexit()
}

func (s *stubTB) run(fn func(testing.TB)) {
	done := make(chan struct{})
	go func() { defer close(done); fn(s) }()
	<-done
	for i := len(s.cleanups) - 1; i >= 0; i-- {
		s.cleanups[i]()
	}
}

func dbName(t *testing.T, dsn string) string {
	t.Helper()
	u, err := url.Parse(dsn)
	if err != nil || u.Query().Get("sslmode") != "disable" {
		t.Fatalf("dsn %q lost the server's query", dsn)
	}
	return strings.TrimPrefix(u.Path, "/")
}

func TestTemplateMigratesOnceAndClonesPerTest(t *testing.T) {
	drv, f := newServer(t)
	migrations := 0
	var tplDSN string
	tp := &Template{Driver: drv, Migrate: func(_ context.Context, dsn string) error {
		migrations++
		tplDSN = dsn
		return nil
	}}
	clones := map[string]bool{}
	for range 3 {
		s := &stubTB{TB: t}
		s.run(func(tb testing.TB) { clones[dbName(t, tp.DSN(tb))] = true })
		if s.fatal != "" {
			t.Fatalf("DSN failed: %s", s.fatal)
		}
	}
	if migrations != 1 || len(clones) != 3 {
		t.Fatalf("migrations = %d, clones = %v; want one migration, three databases", migrations, clones)
	}
	tpl := dbName(t, tplDSN)
	tp.Close() // waits for the clones' drops
	got := f.statements()
	if got[len(got)-1] != "DROP DATABASE IF EXISTS "+tpl+" WITH (FORCE)" {
		t.Errorf("Close: last statement %q", got[len(got)-1])
	}
	log := strings.Join(got, "\n")
	for c := range clones {
		for _, want := range []string{"CREATE DATABASE " + c + " TEMPLATE " + tpl, "DROP DATABASE IF EXISTS " + c + " WITH (FORCE)"} {
			if !strings.Contains(log, want) {
				t.Errorf("no %q in:\n%s", want, log)
			}
		}
	}
	for _, want := range []string{"ALTER DATABASE " + tpl + " ALLOW_CONNECTIONS false", "datname = '" + tpl + "'"} {
		if !strings.Contains(log, want) {
			t.Errorf("template not closed to sessions before cloning, no %q:\n%s", want, log)
		}
	}
}

func TestEmptyIsUnmigrated(t *testing.T) {
	drv, f := newServer(t)
	s := &stubTB{TB: t}
	var name string
	s.run(func(tb testing.TB) { name = dbName(t, Empty(tb, drv)) })
	dropping.Wait()
	got := f.statements()
	if len(got) != 2 || got[0] != "CREATE DATABASE "+name || got[1] != "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)" {
		t.Fatalf("statements = %q", got)
	}
}

func TestFailures(t *testing.T) {
	t.Run("no server skips", func(t *testing.T) {
		t.Setenv(EnvDSN, "")
		s := &stubTB{TB: t}
		s.run(func(tb testing.TB) { Empty(tb, "unused") })
		if s.fatal != "skip" {
			t.Fatalf("got %q, want a skip", s.fatal)
		}
	})
	t.Run("not a URL", func(t *testing.T) {
		t.Setenv(EnvDSN, "host=db dbname=postgres")
		s := &stubTB{TB: t}
		s.run(func(tb testing.TB) { Empty(tb, "unused") })
		if !strings.Contains(s.fatal, "postgres:// URL") {
			t.Fatalf("got %q", s.fatal)
		}
	})
	t.Run("migration fails every caller", func(t *testing.T) {
		drv, _ := newServer(t)
		tp := &Template{Driver: drv, Migrate: func(context.Context, string) error { return errors.New("bad sql") }}
		for range 2 {
			s := &stubTB{TB: t}
			s.run(func(tb testing.TB) { tp.DSN(tb) })
			if !strings.Contains(s.fatal, "template") {
				t.Fatalf("got %q", s.fatal)
			}
		}
	})
	// A template that fails after CREATE has no name for Close: build drops it, or it outlives the run.
	for _, step := range []string{"migrate", "ALTER DATABASE", "pg_terminate_backend"} {
		t.Run("failed template dropped after "+step, func(t *testing.T) {
			drv, f := newServer(t)
			var tplDSN string
			tp := &Template{Driver: drv, Migrate: func(_ context.Context, dsn string) error {
				tplDSN = dsn
				if step == "migrate" {
					return errors.New("bad sql")
				}
				return nil
			}}
			if step != "migrate" {
				f.fail = step
			}
			s := &stubTB{TB: t}
			s.run(func(tb testing.TB) { tp.DSN(tb) })
			if !strings.Contains(s.fatal, "template") {
				t.Fatalf("got %q", s.fatal)
			}
			got := f.statements()
			if want := "DROP DATABASE IF EXISTS " + dbName(t, tplDSN) + " WITH (FORCE)"; got[len(got)-1] != want {
				t.Errorf("statements = %q, want the last %q", got, want)
			}
		})
	}
	t.Run("create refused", func(t *testing.T) {
		drv, f := newServer(t)
		f.fail = "CREATE DATABASE"
		s := &stubTB{TB: t}
		s.run(func(tb testing.TB) { Empty(tb, drv) })
		if !strings.Contains(s.fatal, "create database") {
			t.Fatalf("got %q", s.fatal)
		}
	})
	t.Run("unknown driver", func(t *testing.T) {
		t.Setenv(EnvDSN, "postgres://db/postgres")
		s := &stubTB{TB: t}
		s.run(func(tb testing.TB) { Empty(tb, "nosuchdriver") })
		if !strings.Contains(s.fatal, "open") {
			t.Fatalf("got %q", s.fatal)
		}
	})
}
