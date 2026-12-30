package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

const (
	// busyTimeout is how long to wait for another connection's lock.
	busyTimeout = 5 * time.Second
	// retryPause is the gap between attempts to open a locked database.
	retryPause = 10 * time.Millisecond
)

// sqliteDSN is the connection string for the database file at path:
//   - WAL, so the readers (HTTP handlers) do not block the writer and a
//     second process (web-ui-api --scrape-once) can open the same file;
//   - busy_timeout, so two writers wait for each other instead of failing;
//   - foreign keys on, as sqld may enforce them and the code is written
//     for it;
//   - immediate transactions, so a write transaction takes the write lock up
//     front (and waits for it) instead of failing when it upgrades from a
//     read lock.
func sqliteDSN(path string, foreignKeys bool) string {
	q := url.Values{}
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", fmt.Sprintf("busy_timeout(%d)", busyTimeout.Milliseconds()))
	if foreignKeys {
		q.Add("_pragma", "foreign_keys(1)")
	}
	q.Set("_txlock", "immediate")
	return "file:" + path + "?" + strings.ReplaceAll(q.Encode(), "+", "%20")
}

// OpenSQLite opens (creating it if need be) the SQLite database at path.
func OpenSQLite(ctx context.Context, path string) (*sql.DB, error) {
	return openSQLiteDB(ctx, path, true)
}

func openSQLiteDB(ctx context.Context, path string, foreignKeys bool) (*sql.DB, error) {
	if path == "" {
		return nil, fmt.Errorf("open sqlite: empty path")
	}
	db, err := sql.Open("sqlite", sqliteDSN(path, foreignKeys))
	if err != nil {
		return nil, fmt.Errorf("open sqlite %s: %w", path, err)
	}
	// A handful of connections: reads run beside the one writer (WAL).
	db.SetMaxOpenConns(4)
	if err := pingWaiting(ctx, db); err != nil {
		db.Close()
		return nil, fmt.Errorf("open sqlite %s: %w", path, err)
	}
	return db, nil
}

// pingWaiting pings db, trying again for up to busyTimeout while the file is
// locked. busy_timeout does not cover the switch to WAL: of two processes that
// open a file not yet in WAL mode, one can be refused without waiting.
func pingWaiting(ctx context.Context, db *sql.DB) error {
	deadline := time.Now().Add(busyTimeout)
	for {
		err := db.PingContext(ctx)
		if !isLocked(err) || time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w: %w", ctx.Err(), err)
		case <-time.After(retryPause):
		}
	}
}

// isLocked reports whether err is SQLite's busy or locked error.
func isLocked(err error) bool {
	var e *sqlite.Error
	if !errors.As(err, &e) {
		return false
	}
	primary := e.Code() & 0xff
	return primary == sqlite3.SQLITE_BUSY || primary == sqlite3.SQLITE_LOCKED
}
