package store

import (
	"context"
	"database/sql"
	_ "embed"
	"path/filepath"
	"strings"
	"testing"
)

// schemaV0 is what the last release without schema versions ran at every
// start, frozen so these tests keep meaning "upgrade from that release".
//
//go:embed testdata/schema_v0.sql
var schemaV0 string

// openFile opens path as the application does, without migrating.
func openFile(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := OpenSQLite(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// seed puts one made-up row in each of the main tables.
func seed(t *testing.T, db *sql.DB) {
	t.Helper()
	mustExec(t, db, `INSERT INTO events (id, slug, title, url) VALUES (1, 's', 't', 'u')`)
	mustExec(t, db, `INSERT INTO notifications (event_id, status) VALUES (1, 'sent')`)
	mustExec(t, db, `INSERT INTO watches (slug) VALUES ('a-1')`)
}

// todayDB is a seeded database as the previous release leaves it.
func todayDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	db := openFile(t, path)
	mustExec(t, db, schemaV0)
	seed(t, db)
	return db
}

// dump renders the rows of q, one per line.
func dump(t *testing.T, db *sql.DB, q string) string {
	t.Helper()
	rows, err := db.Query(q)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	for rows.Next() {
		vals := make([]sql.NullString, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		for _, v := range vals {
			out.WriteString(v.String + "|")
		}
		out.WriteString("\n")
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

const (
	masterQuery = `SELECT type, name, tbl_name, sql FROM sqlite_master ORDER BY type, name`
	dataQuery   = `SELECT * FROM events, notifications, watches`
)

func requireVersion(t *testing.T, db *sql.DB, want string) {
	t.Helper()
	if got := scalar(t, db, `PRAGMA user_version`); got != want {
		t.Errorf("user_version = %s, want %s", got, want)
	}
}

func requireSame(t *testing.T, what, got, want string) {
	t.Helper()
	if got != want {
		t.Errorf("%s differs:\n%s\nwant:\n%s", what, got, want)
	}
}

func requireMigrate(t *testing.T, db *sql.DB) {
	t.Helper()
	if err := Migrate(context.Background(), db); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
}

func TestMigrateFreshDatabaseIsVersion1WithTodaysSchema(t *testing.T) {
	dir := t.TempDir()
	today := todayDB(t, filepath.Join(dir, "today.db"))
	fresh := openFile(t, filepath.Join(dir, "fresh.db"))
	requireMigration1(t, fresh)

	requireVersion(t, fresh, "1")
	requireSame(t, "sqlite_master", dump(t, fresh, masterQuery), dump(t, today, masterQuery))
}

func TestMigrateUpgradesTodaysDatabaseUntouched(t *testing.T) {
	dir := t.TempDir()
	db := todayDB(t, filepath.Join(dir, "today.db"))
	schema, data := dump(t, db, masterQuery), dump(t, db, dataQuery)

	requireMigration1(t, db)

	requireVersion(t, db, "1")
	requireSame(t, "sqlite_master", dump(t, db, masterQuery), schema)
	requireSame(t, "data", dump(t, db, dataQuery), data)

	// A backup keeps the version, so restoring it needs no upgrade.
	copyPath := filepath.Join(dir, "copy.db")
	mustExec(t, db, `VACUUM INTO ?`, copyPath)
	requireVersion(t, openFile(t, copyPath), "1")
}

// The next release's migration only adds to what migration 1 left.
func TestMigration2AddsTheChangeHistory(t *testing.T) {
	db := todayDB(t, filepath.Join(t.TempDir(), "x.db"))
	const old = `SELECT e.id, slug, title, url, status, event_id FROM events e, notifications`
	data := dump(t, db, old)

	requireMigrate(t, db)

	requireVersion(t, db, "2")
	requireSame(t, "data", dump(t, db, old), data)
	mustExec(t, db, `INSERT INTO event_changes (event_id, kind, detected_at) VALUES (1, 'back_on_hub', 'now')`)
	mustExec(t, db, `UPDATE notifications SET change_id = 1`)
	if _, err := db.Exec(`INSERT INTO event_changes (event_id, kind, detected_at) VALUES (1, 'other', 'now')`); err == nil {
		t.Error("an unknown kind was accepted")
	}
}

func requireMigration1(t *testing.T, db *sql.DB) {
	t.Helper()
	if err := migrate(context.Background(), db, migrations[:1]); err != nil {
		t.Fatalf("migrate: %v", err)
	}
}

// shape lists the columns and indexes, which unlike sqlite_master's text do
// not depend on whether a column came from CREATE TABLE or ALTER TABLE.
const shape = `
SELECT m.name, c.name, c.type, c."notnull", c.dflt_value, c.pk
  FROM sqlite_master m, pragma_table_info(m.name) c WHERE m.type = 'table'
UNION ALL
SELECT type, name, tbl_name, sql, '', '' FROM sqlite_master WHERE type = 'index'
ORDER BY 1, 2`

// A database from before the 11 added columns, such as an old backup.
func TestMigrateUpgradesAnOlderDatabase(t *testing.T) {
	dir := t.TempDir()
	db := openFile(t, filepath.Join(dir, "old.db"))
	mustExec(t, db, schemaV0)
	mustExec(t, db, `DROP INDEX idx_notifications_event_delivery_seq;
		DROP INDEX idx_notifications_dedup;
		DROP INDEX idx_notifications_due`)
	for table, defs := range map[string][]string{"events": addedEventColumns, "notifications": addedNotificationColumns} {
		for _, def := range defs {
			name, _, _ := strings.Cut(def, " ")
			mustExec(t, db, "ALTER TABLE "+table+" DROP COLUMN "+name)
		}
	}
	seed(t, db)
	const old = `SELECT e.id, slug, title, url, status, event_id FROM events e, notifications`
	data := dump(t, db, old)

	requireMigrate(t, db)

	requireVersion(t, db, "2")
	requireSame(t, "data", dump(t, db, old), data)
	fresh := openFile(t, filepath.Join(dir, "fresh.db"))
	requireMigrate(t, fresh)
	requireSame(t, "schema", dump(t, db, shape), dump(t, fresh, shape))
}

func TestMigrateTwiceWritesNothing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.db")
	db := todayDB(t, path)
	requireMigrate(t, db)

	// data_version changes on one connection when another commits.
	watcher := openFile(t, path)
	watcher.SetMaxOpenConns(1)
	before := scalar(t, watcher, `PRAGMA data_version`)
	requireMigrate(t, db)
	requireSame(t, "data_version", scalar(t, watcher, `PRAGMA data_version`), before)
	requireVersion(t, db, "2")
}

func TestOpenRefusesANewerDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.db")
	db := openFile(t, path)
	mustExec(t, db, `PRAGMA user_version = 3`)

	_, err := Open(context.Background(), Options{Path: path, AllowEmpty: true})
	for _, want := range []string{"version 3", "only knows up to 2", "newer release", "backup"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("Open = %v, want an error containing %q", err, want)
		}
	}
	requireVersion(t, db, "3")
	requireSame(t, "sqlite_master", dump(t, db, masterQuery), "")
}

func TestMigrateRefusesANegativeVersion(t *testing.T) {
	db := openFile(t, filepath.Join(t.TempDir(), "x.db"))
	mustExec(t, db, `PRAGMA user_version = -1`)
	if err := Migrate(context.Background(), db); err == nil || !strings.Contains(err.Error(), "version -1") {
		t.Fatalf("Migrate = %v, want an error naming version -1", err)
	}
}

// The previous release ignores user_version and runs its statements again
// (its ADD COLUMNs tolerate the duplicates), so a rollback to it starts.
func TestPreviousReleaseStatementsRunOnAnUpgradedDatabase(t *testing.T) {
	db := todayDB(t, filepath.Join(t.TempDir(), "x.db"))
	requireMigrate(t, db)
	mustExec(t, db, schemaV0)
	requireVersion(t, db, "2")
}

func TestMigrateFailureLeavesTheDatabaseAsItWas(t *testing.T) {
	db := openFile(t, filepath.Join(t.TempDir(), "x.db"))
	// The tables are created before the index on this one fails.
	mustExec(t, db, `CREATE TABLE notifications (id INTEGER PRIMARY KEY)`)
	schema := dump(t, db, masterQuery)

	if err := Migrate(context.Background(), db); err == nil {
		t.Fatal("Migrate = nil error")
	}

	requireVersion(t, db, "0")
	requireSame(t, "sqlite_master", dump(t, db, masterQuery), schema)
}
