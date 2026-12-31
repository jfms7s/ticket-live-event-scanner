// Package store holds the SQLite database opener and the schema
// shared by every service that talks to the database (web-ui-api writes
// it, scraper reads known event IDs from it).
package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// Schema is the tables and indexes of schema version 1. It is frozen: change
// the database with a new migration (see migrations), not by editing it.
//
// Date and time columns are TEXT, not DATE/TIMESTAMP: the code writes and
// reads them as text, and a DATE-typed column makes modernc.org/sqlite
// parse them into time.Time on the way out (a different string than was
// stored).
const Schema = `
CREATE TABLE IF NOT EXISTS events (
    id            INTEGER PRIMARY KEY,
    slug          TEXT NOT NULL,
    title         TEXT NOT NULL,
    venue         TEXT,
    category      TEXT,
    event_date    TEXT,
    url           TEXT NOT NULL,
    image_url     TEXT,
    discovered_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,
    purchased     BOOLEAN NOT NULL DEFAULT 0,
    invite_status TEXT CHECK (invite_status IN ('pending','sent','failed')),
    invite_error  TEXT,
    hidden        BOOLEAN NOT NULL DEFAULT 0,
    hub_slug      TEXT
);

CREATE TABLE IF NOT EXISTS notifications (
    id                  INTEGER PRIMARY KEY AUTOINCREMENT,
    event_id            INTEGER NOT NULL REFERENCES events(id),
    status              TEXT NOT NULL CHECK (status IN ('pending','sent','failed')),
    telegram_message_id TEXT,
    attempted_at        TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,
    confirmed_at        TEXT,
    error               TEXT,
    triggered_by        TEXT NOT NULL DEFAULT 'scraper',
    delivery_seq        INTEGER,
    channel             TEXT NOT NULL DEFAULT 'telegram',
    dedup_key           TEXT,
    attempts            INTEGER NOT NULL DEFAULT 0,
    next_attempt_at     TEXT,
    last_attempt_started_at TEXT
);

-- The hub pages the scraper tracks (package watch). web-ui-api manages the
-- rows; the scraper reads them and seeds the table once from
-- TICKETLINE_HUB_PAGES.
CREATE TABLE IF NOT EXISTS watches (
    slug     TEXT PRIMARY KEY,
    label    TEXT NOT NULL DEFAULT '',
    enabled  BOOLEAN NOT NULL DEFAULT 1,
    added_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP
);


-- Sessions the parser rejected: left alone until until (UTC), then fetched again.
CREATE TABLE IF NOT EXISTS skipped_sessions (
    event_id INTEGER PRIMARY KEY,
    reason   TEXT NOT NULL,
    until    TEXT NOT NULL
);

-- The scraper's run log: one row per hub per run, JSON as the runs package writes it.
CREATE TABLE IF NOT EXISTS scraper_runs (
    key        TEXT PRIMARY KEY,
    value      TEXT NOT NULL,
    created_at TEXT NOT NULL
);

-- The weekly digests sent, by ISO week, so one goes out per week.
CREATE TABLE IF NOT EXISTS digests (
    week    TEXT PRIMARY KEY,
    sent_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_notifications_event_id ON notifications(event_id);
CREATE INDEX IF NOT EXISTS idx_events_discovered_at ON events(discovered_at);
`

// addedEventColumns are events columns added, before schema versions, after
// the table already existed in production, where CREATE TABLE IF NOT EXISTS
// in Schema is a no-op. Migration 1 adds each one with ALTER TABLE, and each
// matches its line in Schema. Frozen, like Schema.
var addedEventColumns = []string{
	"purchased BOOLEAN NOT NULL DEFAULT 0",
	"invite_status TEXT CHECK (invite_status IN ('pending','sent','failed'))",
	"invite_error TEXT",
	// hidden is the dashboard's Remove: the row stays as the record that
	// the event was already notified.
	"hidden BOOLEAN NOT NULL DEFAULT 0",
	// hub_slug is the tracked hub page that listed the event (NULL on rows
	// from before it was recorded).
	"hub_slug TEXT",
}

// addedNotificationColumns are notifications columns added after the
// table already existed in production; frozen, like addedEventColumns.
var addedNotificationColumns = []string{
	// delivery_seq numbered the discovery message a row was made for, back
	// when notifications arrived over a message stream. Nothing writes it
	// now; rows made since the outbox are NULL.
	"delivery_seq INTEGER",
	// The outbox (see package outbox): a notification is a queued delivery.
	"channel TEXT NOT NULL DEFAULT 'telegram'",
	"dedup_key TEXT",
	"attempts INTEGER NOT NULL DEFAULT 0",
	"next_attempt_at TEXT",
	"last_attempt_started_at TEXT",
}

// postColumnIndexes reference added columns, so migration 1 creates them after
// the ADD COLUMNs rather than in Schema, which runs first and would fail on
// an older table that lacks the column. SQLite treats NULLs as distinct in
// a UNIQUE index, so rows without delivery_seq never conflict.
const postColumnIndexes = `
CREATE UNIQUE INDEX IF NOT EXISTS idx_notifications_event_delivery_seq ON notifications(event_id, delivery_seq);
CREATE UNIQUE INDEX IF NOT EXISTS idx_notifications_dedup ON notifications(event_id, channel, dedup_key);
CREATE INDEX IF NOT EXISTS idx_notifications_due ON notifications(next_attempt_at) WHERE status = 'pending';
`

// execer is what addColumn needs of a transaction or database.
type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// addColumn runs ALTER TABLE ... ADD COLUMN, treating "duplicate column
// name" as already applied, since SQLite has no ADD COLUMN IF NOT EXISTS.
// Only migration 1 needs that: production has its columns at version 0.
func addColumn(ctx context.Context, db execer, table, def string) error {
	if _, err := db.ExecContext(ctx, "ALTER TABLE "+table+" ADD COLUMN "+def); err != nil {
		if !strings.Contains(err.Error(), "duplicate column name") {
			name, _, _ := strings.Cut(def, " ")
			return fmt.Errorf("add %s.%s column: %w", table, name, err)
		}
	}
	return nil
}

// createVersion1 is migration 1: it creates the schema on a fresh database,
// and on one from before schema versions adds whatever it lacks.
func createVersion1(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, Schema); err != nil {
		return fmt.Errorf("tables: %w", err)
	}

	for _, col := range addedEventColumns {
		if err := addColumn(ctx, tx, "events", col); err != nil {
			return err
		}
	}

	for _, col := range addedNotificationColumns {
		if err := addColumn(ctx, tx, "notifications", col); err != nil {
			return err
		}
	}

	if _, err := tx.ExecContext(ctx, postColumnIndexes); err != nil {
		return fmt.Errorf("indexes: %w", err)
	}

	return nil
}

// migration takes the schema up one version, inside tx.
type migration func(ctx context.Context, tx *sql.Tx) error

// migrations[i] takes a database from PRAGMA user_version i to i+1.
//
// To change the schema, append a func here (createVersion1 is migration 1, so
// the next is migration 2) and leave the earlier ones as they are: databases
// already past them never run them again. A migration runs once, in one
// transaction with its version number, so it needs no IF NOT EXISTS and no
// tolerance of errors. Foreign keys are on, and SQLite ignores PRAGMA
// foreign_keys inside a transaction: rebuilding a table that another one
// references needs them turned off around the transaction, which the runner
// does not do yet. A release refuses a database with a higher version than it
// knows, so after a new migration the release before it no longer starts.
// Releases from before schema versions don't check: on a database past
// version 1 they start and put back what a migration removed, so never roll
// back to one of those.
var migrations = []migration{createVersion1, addEventChanges}

// eventChangesSchema is migration 2: the history of a stored session's date
// moves and disappearances from its hub page, what the scraper remembers
// between runs to report them (see package discovery), and the change a
// queued notification announces (NULL: it announces the event itself).
const eventChangesSchema = `
CREATE TABLE event_changes (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    event_id    INTEGER NOT NULL REFERENCES events(id),
    kind        TEXT NOT NULL CHECK (kind IN ('date_changed','removed_from_hub','back_on_hub')),
    old_date    TEXT,
    new_date    TEXT,
    detected_at TEXT NOT NULL
);
CREATE INDEX idx_event_changes_event ON event_changes(event_id);
ALTER TABLE notifications ADD COLUMN change_id INTEGER REFERENCES event_changes(id);
ALTER TABLE events ADD COLUMN date_compared BOOLEAN NOT NULL DEFAULT 0;
ALTER TABLE events ADD COLUMN hub_disagreed BOOLEAN NOT NULL DEFAULT 0;
ALTER TABLE events ADD COLUMN missing_since TEXT;
ALTER TABLE events ADD COLUMN missing_runs INTEGER NOT NULL DEFAULT 0;
`

func addEventChanges(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, eventChangesSchema)
	return err
}

// Migrate brings the database up to the latest schema version. It writes
// nothing when the database is already there, and fails on a newer one. db
// should come from OpenSQLite: its immediate transactions are what make two
// processes migrating at once take turns.
func Migrate(ctx context.Context, db *sql.DB) error {
	return migrate(ctx, db, migrations)
}

func migrate(ctx context.Context, db *sql.DB, steps []migration) error {
	version, err := schemaVersion(ctx, db, len(steps))
	if err != nil {
		return fmt.Errorf("migrate schema: %w", err)
	}

	for i := version; i < len(steps); i++ {
		if err := applyMigration(ctx, db, i+1, steps); err != nil {
			return fmt.Errorf("migrate schema to version %d: %w", i+1, err)
		}
	}

	return nil
}

// schemaVersion reads PRAGMA user_version and refuses one above latest.
func schemaVersion(ctx context.Context, q interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}, latest int) (int, error) {
	var version int
	if err := q.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return 0, fmt.Errorf("read user_version: %w", err)
	}
	if version < 0 {
		return 0, fmt.Errorf("the database has schema version %d, which no release writes: restore a backup", version)
	}
	if version > latest {
		return 0, fmt.Errorf("the database is at schema version %d, but this release only knows up to %d: "+
			"run the newer release that upgraded it (or a later one), or restore a backup taken before the upgrade", version, latest)
	}
	return version, nil
}

// applyMigration runs steps[version-1] and records version, both or neither.
func applyMigration(ctx context.Context, db *sql.DB, version int, steps []migration) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() // a no-op after Commit

	// Read again now the write lock is held: another process may have
	// migrated while this one waited for it.
	current, err := schemaVersion(ctx, tx, len(steps))
	if err != nil || current >= version {
		return err
	}

	if err := steps[version-1](ctx, tx); err != nil {
		return err
	}
	// PRAGMA takes no bound parameters.
	if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", version)); err != nil {
		return fmt.Errorf("set user_version: %w", err)
	}

	return tx.Commit()
}
