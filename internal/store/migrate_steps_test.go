package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
)

// step is a migration that runs the given statements and then returns err.
func step(err error, statements string) migration {
	return func(ctx context.Context, tx *sql.Tx) error {
		if _, e := tx.ExecContext(ctx, statements); e != nil {
			return e
		}
		return err
	}
}

// DDL, data and the version roll back together, whether the migration or its
// COMMIT fails.
func TestFailedMigrationRollsBack(t *testing.T) {
	const change = `CREATE TABLE extra (n INTEGER); ALTER TABLE events RENAME COLUMN title TO name; PRAGMA user_version = 2;`
	for name, failing := range map[string]migration{
		"step": step(errors.New("boom"), change),
		// A deferred foreign key violation is only reported by COMMIT.
		"commit": step(nil, change+`PRAGMA defer_foreign_keys = 1; INSERT INTO notifications (event_id, status) VALUES (99, 'sent')`),
	} {
		t.Run(name, func(t *testing.T) {
			db := todayDB(t, filepath.Join(t.TempDir(), "x.db"))
			requireMigration1(t, db)
			db.SetMaxOpenConns(1) // the failed transaction's connection is reused
			schema, data := dump(t, db, masterQuery), dump(t, db, dataQuery)

			if err := migrate(context.Background(), db, []migration{createVersion1, failing}); err == nil {
				t.Fatal("migrate = nil error")
			}

			requireVersion(t, db, "1")
			requireSame(t, "sqlite_master", dump(t, db, masterQuery), schema)
			requireSame(t, "data", dump(t, db, dataQuery), data)
			mustExec(t, db, `INSERT INTO watches (slug) VALUES ('b-2')`)
		})
	}
}

// A process that dies in the middle of a migration leaves no part of it. The
// test runs itself again as the process that dies.
func TestCrashDuringMigrationLeavesNoPartOfIt(t *testing.T) {
	const env = "STORE_TEST_CRASH_DB"
	if path := os.Getenv(env); path != "" {
		die := func(ctx context.Context, tx *sql.Tx) error {
			if err := createVersion1(ctx, tx); err != nil {
				return err
			}
			os.Exit(3)
			return nil
		}
		t.Fatal(migrate(context.Background(), openFile(t, path), []migration{die}))
	}

	path := filepath.Join(t.TempDir(), "x.db")
	cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$")
	cmd.Env = append(os.Environ(), env+"="+path)
	var exit *exec.ExitError
	if out, err := cmd.CombinedOutput(); !errors.As(err, &exit) || exit.ExitCode() != 3 {
		t.Fatalf("child = %v, want exit 3:\n%s", err, out)
	}

	db := openFile(t, path)
	requireVersion(t, db, "0")
	requireSame(t, "sqlite_master", dump(t, db, masterQuery), "")
	requireMigrate(t, db)
	requireVersion(t, db, "2")
}

// Processes migrating at once take turns, and each migration runs once. The
// second one here would fail if it ran twice.
func TestConcurrentMigrationsRunEachOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.db")
	var runs atomic.Int32
	steps := []migration{createVersion1, func(ctx context.Context, tx *sql.Tx) error {
		runs.Add(1)
		return step(nil, `ALTER TABLE events ADD COLUMN extra TEXT`)(ctx, tx)
	}}
	handles := make([]*sql.DB, 4)
	for i := range handles {
		handles[i] = openFile(t, path)
	}

	var wg sync.WaitGroup
	for _, db := range handles {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := migrate(context.Background(), db, steps); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()

	if got := runs.Load(); got != 1 {
		t.Errorf("migration 2 ran %d times, want 1", got)
	}
	requireVersion(t, handles[0], "2")
}
