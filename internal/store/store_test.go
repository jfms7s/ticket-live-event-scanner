package store

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
)

// openSQLite opens a temp-file SQLite database through the same driver the
// tests use elsewhere (modernc.org/sqlite, imported by this test file).
func openSQLite(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+t.TempDir()+"/store.db")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	return db
}

// migrateTwice runs Migrate twice, the second run proving it is idempotent.
func migrateTwice(t *testing.T, db *sql.DB) {
	t.Helper()
	for i := 0; i < 2; i++ {
		if err := Migrate(context.Background(), db); err != nil {
			t.Fatalf("Migrate run %d: %v", i+1, err)
		}
	}
}

// createEvents creates an events table with the given column list and one
// row (id 1), as an older deployment would have it.
func createEvents(t *testing.T, db *sql.DB, columns string) {
	t.Helper()
	mustExec(t, db, `CREATE TABLE events (`+columns+`)`)
	mustExec(t, db, `INSERT INTO events (id, slug, title, url) VALUES (1, 's', 't', 'u')`)
}

// requireColumns fails for each column missing from table.
func requireColumns(t *testing.T, db *sql.DB, table string, want ...string) {
	t.Helper()
	cols := columnNames(t, db, table)
	for _, c := range want {
		if !cols[c] {
			t.Errorf("%s missing column %q after Migrate", table, c)
		}
	}
}

func columnNames(t *testing.T, db *sql.DB, table string) map[string]bool {
	t.Helper()
	rows, err := db.Query(`SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		t.Fatalf("table_info %s: %v", table, err)
	}
	defer rows.Close()
	cols := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan column: %v", err)
		}
		cols[name] = true
	}
	return cols
}

// TestMigrateAddsColumnsToLegacyEvents runs Migrate on an events table
// created before the purchased and invite columns existed (as production
// has it), twice, and checks the columns arrive and old rows survive.
func TestMigrateAddsColumnsToLegacyEvents(t *testing.T) {
	ctx := context.Background()
	db := openSQLite(t)

	createEvents(t, db, `
		id            INTEGER PRIMARY KEY,
		slug          TEXT NOT NULL,
		title         TEXT NOT NULL,
		venue         TEXT,
		category      TEXT,
		event_date    DATE,
		url           TEXT NOT NULL,
		image_url     TEXT,
		discovered_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP`)

	migrateTwice(t, db)

	requireColumns(t, db, "events", "purchased", "invite_status", "invite_error")

	var purchased bool
	var inviteStatus, inviteError sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT purchased, invite_status, invite_error FROM events WHERE id = 1`).
		Scan(&purchased, &inviteStatus, &inviteError); err != nil {
		t.Fatalf("read legacy row: %v", err)
	}
	if purchased || inviteStatus.Valid || inviteError.Valid {
		t.Errorf("legacy row = (%v, %v, %v), want (false, NULL, NULL)", purchased, inviteStatus, inviteError)
	}

	if _, err := db.ExecContext(ctx, `UPDATE events SET invite_status = 'bogus' WHERE id = 1`); err == nil {
		t.Error("invite_status accepted a value outside pending/sent/failed")
	}
}

// TestMigrateFreshDatabase checks Schema alone yields the invite columns.
func TestMigrateFreshDatabase(t *testing.T) {
	db := openSQLite(t)
	if err := Migrate(context.Background(), db); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	requireColumns(t, db, "events", "purchased", "invite_status", "invite_error")
}

// TestMigrateAddsHiddenColumn checks that a database migrated before soft
// hide existed gains events.hidden, defaulting existing rows to visible.
func TestMigrateAddsHiddenColumn(t *testing.T) {
	ctx := context.Background()
	db := openSQLite(t)

	createEvents(t, db, `
		id INTEGER PRIMARY KEY, slug TEXT NOT NULL, title TEXT NOT NULL, url TEXT NOT NULL,
		discovered_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
		purchased BOOLEAN NOT NULL DEFAULT 0,
		invite_status TEXT CHECK (invite_status IN ('pending','sent','failed')),
		invite_error TEXT`)

	migrateTwice(t, db)

	var hidden bool
	if err := db.QueryRowContext(ctx, `SELECT hidden FROM events WHERE id = 1`).Scan(&hidden); err != nil {
		t.Fatalf("read hidden: %v", err)
	}
	if hidden {
		t.Error("existing row hidden = true after Migrate, want false")
	}

	fresh := openSQLite(t)
	if err := Migrate(ctx, fresh); err != nil {
		t.Fatalf("Migrate fresh: %v", err)
	}
	if !columnNames(t, fresh, "events")["hidden"] {
		t.Error("fresh schema has no events.hidden column")
	}
}

// TestMigrateAddsDeliverySeqToLegacyNotifications runs Migrate twice on a
// notifications table from before delivery_seq existed, with rows in it:
// the column and its unique index arrive, old rows keep NULL, and NULLs
// never conflict with each other.
func TestMigrateAddsDeliverySeqToLegacyNotifications(t *testing.T) {
	ctx := context.Background()
	db := openSQLite(t)

	if _, err := db.ExecContext(ctx, `
		CREATE TABLE events (
			id            INTEGER PRIMARY KEY,
			slug          TEXT NOT NULL,
			title         TEXT NOT NULL,
			venue         TEXT,
			category      TEXT,
			event_date    DATE,
			url           TEXT NOT NULL,
			image_url     TEXT,
			discovered_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
		);
		CREATE TABLE notifications (
			id                  INTEGER PRIMARY KEY AUTOINCREMENT,
			event_id            INTEGER NOT NULL REFERENCES events(id),
			status              TEXT NOT NULL CHECK (status IN ('pending','sent','failed')),
			telegram_message_id TEXT,
			attempted_at        TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			confirmed_at        TIMESTAMP,
			error               TEXT,
			triggered_by        TEXT NOT NULL DEFAULT 'scraper'
		);
		INSERT INTO events (id, slug, title, url) VALUES (1, 's', 't', 'u');
		INSERT INTO notifications (event_id, status) VALUES (1, 'pending'), (1, 'sent');
	`); err != nil {
		t.Fatalf("create legacy tables: %v", err)
	}

	migrateTwice(t, db)

	if !columnNames(t, db, "notifications")["delivery_seq"] {
		t.Fatal("notifications missing delivery_seq after Migrate")
	}
	var nullRows int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM notifications WHERE delivery_seq IS NULL`).Scan(&nullRows); err != nil {
		t.Fatalf("count legacy rows: %v", err)
	}
	if nullRows != 2 {
		t.Errorf("legacy rows with NULL delivery_seq = %d, want 2", nullRows)
	}

	if _, err := db.ExecContext(ctx, `INSERT INTO notifications (event_id, status, delivery_seq) VALUES (1, 'pending', 7)`); err != nil {
		t.Fatalf("insert with delivery_seq: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO notifications (event_id, status, delivery_seq) VALUES (1, 'pending', 7)`); err == nil {
		t.Error("a second row with the same (event_id, delivery_seq) was accepted; want the unique index to reject it")
	}
}

// TestMigrateFreshDatabaseTwiceHasDeliverySeq checks a fresh database gets
// delivery_seq and its unique index from Schema plus Migrate, run twice.
func TestMigrateFreshDatabaseTwiceHasDeliverySeq(t *testing.T) {
	ctx := context.Background()
	db := openSQLite(t)
	migrateTwice(t, db)
	if !columnNames(t, db, "notifications")["delivery_seq"] {
		t.Fatal("notifications missing delivery_seq")
	}
	var unique int
	if err := db.QueryRowContext(ctx,
		`SELECT "unique" FROM pragma_index_list('notifications') WHERE name = 'idx_notifications_event_delivery_seq'`).Scan(&unique); err != nil {
		t.Fatalf("read index: %v", err)
	}
	if unique != 1 {
		t.Errorf("idx_notifications_event_delivery_seq unique = %d, want 1", unique)
	}
}

// orderedColumns lists a table's columns in declaration order.
func orderedColumns(t *testing.T, db *sql.DB, table string) []string {
	t.Helper()
	rows, err := db.Query(`SELECT name FROM pragma_table_info(?) ORDER BY cid`, table)
	if err != nil {
		t.Fatalf("table_info %s: %v", table, err)
	}
	defer rows.Close()
	var cols []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan column: %v", err)
		}
		cols = append(cols, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("table_info %s: %v", table, err)
	}
	return cols
}

// TestMigratedColumns pins the exact column lists a fresh Migrate produces,
// so a column added to Schema without a test (or dropped) fails here.
func TestMigratedColumns(t *testing.T) {
	db := openSQLite(t)
	if err := Migrate(context.Background(), db); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	want := map[string][]string{
		"events": {"id", "slug", "title", "venue", "category", "event_date", "url", "image_url",
			"discovered_at", "purchased", "invite_status", "invite_error", "hidden", "hub_slug", "date_compared", "hub_disagreed", "missing_since", "missing_runs"},
		"notifications": {"id", "event_id", "status", "telegram_message_id", "attempted_at",
			"confirmed_at", "error", "triggered_by", "delivery_seq", "channel", "dedup_key", "attempts",
			"next_attempt_at", "last_attempt_started_at", "change_id"},
	}
	for table, cols := range want {
		if got := orderedColumns(t, db, table); !slices.Equal(got, cols) {
			t.Errorf("%s columns = %v, want %v", table, got, cols)
		}
	}
}

// TestMigrateAddedColumnsMatchSchema checks every ALTER TABLE definition
// Migrate applies to an old table is the same text as its Schema line, so
// fresh and upgraded databases end up with the same column definitions.
func TestMigrateAddedColumnsMatchSchema(t *testing.T) {
	for _, def := range append(append([]string{}, addedEventColumns...), addedNotificationColumns...) {
		if !containsLine(Schema, def) {
			t.Errorf("added column %q has no identical line in Schema", def)
		}
	}
}

// containsLine reports whether some line of schema, with spacing collapsed
// and a trailing comma dropped, equals def with spacing collapsed.
func containsLine(schema, def string) bool {
	norm := func(s string) string {
		return strings.Join(strings.Fields(strings.TrimSuffix(strings.TrimSpace(s), ",")), " ")
	}
	for _, line := range strings.Split(schema, "\n") {
		if norm(line) == norm(def) {
			return true
		}
	}
	return false
}

// TestMigrateAddsHubSlugColumn checks that a database from before hubs were
// recorded gains a nullable events.hub_slug, leaving existing rows NULL.
func TestMigrateAddsHubSlugColumn(t *testing.T) {
	ctx := context.Background()
	db := openSQLite(t)

	createEvents(t, db, `
		id INTEGER PRIMARY KEY, slug TEXT NOT NULL, title TEXT NOT NULL, url TEXT NOT NULL,
		discovered_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
		purchased BOOLEAN NOT NULL DEFAULT 0, invite_status TEXT, invite_error TEXT,
		hidden BOOLEAN NOT NULL DEFAULT 0`)

	migrateTwice(t, db)

	var hub sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT hub_slug FROM events WHERE id = 1`).Scan(&hub); err != nil {
		t.Fatalf("read hub_slug: %v", err)
	}
	if hub.Valid {
		t.Errorf("existing row hub_slug = %q, want NULL", hub.String)
	}
}

func TestMigrateReportsFailures(t *testing.T) {
	ctx := context.Background()

	closed := openSQLite(t)
	closed.Close()
	if err := Migrate(ctx, closed); err == nil || !strings.Contains(err.Error(), "migrate schema") {
		t.Errorf("Migrate on a closed database = %v, want a migrate schema error", err)
	}

	// A notifications table without event_id cannot take the schema's or
	// the post-column indexes.
	broken := openSQLite(t)
	mustExec(t, broken, `CREATE TABLE notifications (id INTEGER PRIMARY KEY)`)
	if err := Migrate(ctx, broken); err == nil || !strings.Contains(err.Error(), "migrate") {
		t.Errorf("Migrate over an incompatible notifications table = %v, want an error", err)
	}
}

func TestAddColumnNamesTheColumnThatFailed(t *testing.T) {
	db := openSQLite(t)
	err := addColumn(context.Background(), db, "no_such_table", "extra TEXT")
	if err == nil || !strings.Contains(err.Error(), "add no_such_table.extra column") {
		t.Errorf("addColumn error = %v, want one naming the table and column", err)
	}
}
