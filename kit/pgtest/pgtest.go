// Package pgtest gives each test its own Postgres database, cloned from a template migrated once per test process.
//
// A fresh schema per test pays every migration on every test (noergler: 46 files, ~70 ms against a ~20 ms test body)
// and serialises parallel tests on the migrator's advisory lock, which is per database. A clone (CREATE DATABASE …
// TEMPLATE, Postgres 15+'s default WAL_LOG strategy) takes ~10 ms, migrates nothing and isolates the test, so
// t.Parallel works. Never FILE_COPY: it forces a checkpoint, 7.5 s a clone. Measured on ship check's server, which
// runs without fsync; with fsync on Docker for Mac every clone and commit queues on the disk.
//
// SHIP_TEST_DSN (ship check starts ship.yaml's Postgres and sets it) names the server; without it a test skips. It is
// a URL (postgres://…): a clone's name replaces its path. The driver is the caller's (database/sql name, "pgx" for
// github.com/jackc/pgx/v5/stdlib), so kit stays free of dependencies.
package pgtest

import (
	"context"
	"crypto/rand"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// EnvDSN is the server's DSN, set by ship check.
const EnvDSN = "SHIP_TEST_DSN"

// Template is a schema migrated once per test process; declare one as a package variable and take a clone per test.
type Template struct {
	// Driver is the database/sql driver name.
	Driver string
	// Migrate brings the empty database at dsn to the current schema. It closes what it opened before it returns:
	// Postgres refuses to clone a database with sessions on it (stragglers are terminated, not waited for).
	Migrate func(ctx context.Context, dsn string) error

	once sync.Once
	name string
	err  error
}

// DSN returns the DSN of a fresh database holding the migrated schema, dropped at cleanup. A failed migration fails
// every test that asks, with the same error.
func (tp *Template) DSN(t testing.TB) string {
	t.Helper()
	base, admin := server(t, tp.Driver)
	tp.once.Do(func() { tp.name, tp.err = tp.build(admin, base) })
	if tp.err != nil {
		t.Fatalf("pgtest: template: %v", tp.err)
	}
	return create(t, admin, base, " TEMPLATE "+tp.name)
}

// Close waits for the clones' drops and drops the template. Call it from TestMain after m.Run; without it the template
// and the last clones stay until the server goes, which for ship check's container is the end of the run.
func (tp *Template) Close() {
	dropping.Wait()
	if tp.name == "" {
		return
	}
	if a, ok := admins.Load(adminKey(tp.Driver, os.Getenv(EnvDSN))); ok {
		_, _ = a.(*sql.DB).ExecContext(context.Background(), "DROP DATABASE IF EXISTS "+tp.name+" WITH (FORCE)")
	}
}

func (tp *Template) build(admin *sql.DB, base *url.URL) (_ string, err error) {
	ctx := context.Background()
	name := newName("pgtest_tpl")
	if _, err := admin.ExecContext(ctx, "CREATE DATABASE "+name); err != nil {
		return "", err
	}
	// A failed build leaves no name for Close to drop: drop the half-built template here, or it outlives the run.
	defer func() {
		if err != nil {
			_, _ = admin.ExecContext(ctx, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
		}
	}()
	if err := tp.Migrate(ctx, dsnFor(base, name)); err != nil {
		return "", fmt.Errorf("migrate: %w", err)
	}
	// A clone waits up to 5 s while anyone is connected to the template, autovacuum included (it comes to analyze a
	// freshly migrated database). No connections allowed keeps every newcomer out; what is still there is terminated.
	for _, q := range []string{
		"ALTER DATABASE " + name + " ALLOW_CONNECTIONS false",
		"SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = '" + name + "'",
	} {
		if _, err := admin.ExecContext(ctx, q); err != nil {
			return "", err
		}
	}
	return name, nil
}

// Empty returns the DSN of a fresh, unmigrated database, dropped at cleanup: for tests of the migrations themselves.
func Empty(t testing.TB, driver string) string {
	t.Helper()
	base, admin := server(t, driver)
	return create(t, admin, base, "")
}

// create takes a slot and a fresh database. Open the test's pool after it, so t.Cleanup (last in, first out) closes the
// pool before the slot is given back.
func create(t testing.TB, admin *sql.DB, base *url.URL, clause string) string {
	t.Helper()
	live <- struct{}{}
	name := newName("pgtest")
	if _, err := admin.ExecContext(context.Background(), "CREATE DATABASE "+name+clause); err != nil {
		<-live
		t.Fatalf("pgtest: create database: %v", err)
	}
	t.Cleanup(func() {
		<-live
		// In the background: DROP waits until the backends of the pool just closed have exited, up to a second
		// under load, and a slot held that long starves the parallel tests. FORCE: a pool the test left open must
		// not keep the database alive.
		dropping.Go(func() {
			_, _ = admin.ExecContext(context.Background(), "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
		})
	})
	return dsnFor(base, name)
}

// MaxLive is how many databases one test process uses at once; a parallel test past it waits for a slot. Postgres
// allows 100 connections, and five go test runs at once (a busy machine) times MaxLive times the test's pool, plus
// the admin pools, must stay below that: with a pool of 3, 5 × (4 × 3 + 4) is 80. A test that takes two databases
// holds two slots.
const MaxLive = 4

var (
	live     = make(chan struct{}, MaxLive)
	dropping sync.WaitGroup
	seq      atomic.Int64
	admins   sync.Map // driver + DSN -> *sql.DB, one per process, never closed
)

// newName is unique per process and across the parallel processes of one go test run. run keeps it apart from what
// an earlier, killed run leaked: Linux reuses pids, and the pid alone would fail the next CREATE DATABASE with a bare
// 42P04 (netra hit it).
func newName(prefix string) string {
	return fmt.Sprintf("%s_%d_%s_%d", prefix, os.Getpid(), run, seq.Add(1))
}

// Lower case: Postgres folds the unquoted name, the DSN's path is taken as written.
var run = strings.ToLower(rand.Text()[:8])

func adminKey(driver, dsn string) string { return driver + "\x00" + dsn }

// server skips without SHIP_TEST_DSN and returns its URL and the process's admin connection to it.
func server(t testing.TB, driver string) (*url.URL, *sql.DB) {
	t.Helper()
	dsn := os.Getenv(EnvDSN)
	if dsn == "" {
		t.Skip(EnvDSN + " not set")
	}
	u, err := url.Parse(dsn)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		t.Fatalf("pgtest: %s must be a postgres:// URL", EnvDSN)
	}
	key := adminKey(driver, dsn)
	if a, ok := admins.Load(key); ok {
		return u, a.(*sql.DB)
	}
	db, err := sql.Open(driver, dsn)
	if err != nil {
		t.Fatalf("pgtest: open: %v", err)
	}
	db.SetMaxOpenConns(4) // creates beside the background drops
	if a, loaded := admins.LoadOrStore(key, db); loaded {
		_ = db.Close()
		return u, a.(*sql.DB)
	}
	return u, db
}

func dsnFor(base *url.URL, name string) string {
	u := *base
	u.Path = "/" + name
	return u.String()
}
