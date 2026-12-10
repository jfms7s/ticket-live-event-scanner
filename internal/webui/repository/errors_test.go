package repository

import (
	"context"
	"testing"
	"time"
)

// Every query reports a database failure as an error rather than an empty
// result.
func TestQueriesFailOnAClosedDatabase(t *testing.T) {
	db := setupTestDB(t)
	db.Close()
	ctx, now := context.Background(), time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)

	calls := map[string]func() error{
		"ListEvents":               func() error { _, err := ListEvents(ctx, db, "", now); return err },
		"GetEvent":                 func() error { _, err := GetEvent(ctx, db, 1, now); return err },
		"SetEventPurchased":        func() error { _, err := SetEventPurchased(ctx, db, 1, true); return err },
		"HideEvent":                func() error { return HideEvent(ctx, db, 1) },
		"ListNotifications":        func() error { _, err := ListNotifications(ctx, db, ""); return err },
		"GetNotificationsForEvent": func() error { _, err := GetNotificationsForEvent(ctx, db, 1); return err },
		"listNotificationsByEvent": func() error { _, err := listNotificationsByEvent(ctx, db); return err },
	}
	for name, call := range calls {
		if err := call(); err == nil {
			t.Errorf("%s on a closed database: want an error", name)
		}
	}
}

func TestListEventsFailsWhenTheNotificationsQueryFails(t *testing.T) {
	db := setupTestDB(t)
	defer db.Close()
	mustExec(t, db, `DROP TABLE notifications`)
	if _, err := ListEvents(context.Background(), db, "", time.Now()); err == nil {
		t.Error("ListEvents without a notifications table: want an error")
	}
}

func TestScanFailuresAreReported(t *testing.T) {
	db := setupTestDB(t)
	defer db.Close()
	ctx := context.Background()
	// A NULL title cannot be scanned into a string.
	mustExec(t, db, `PRAGMA foreign_keys = OFF`)
	mustExec(t, db, `CREATE TABLE bad AS SELECT * FROM events`)
	mustExec(t, db, `DROP TABLE events`)
	mustExec(t, db, `ALTER TABLE bad RENAME TO events`)
	mustExec(t, db, `INSERT INTO events (id, slug, title, url, hidden) VALUES (1, 'a', NULL, 'https://x', 0)`)
	if _, err := ListEvents(ctx, db, "", time.Now()); err == nil {
		t.Error("ListEvents with an unscannable row: want an error")
	}
}
