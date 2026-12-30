package repository

import (
	"context"
	"slices"
	"testing"
	"time"
)

func TestNotificationsAreNewestFirstAndHideInvites(t *testing.T) {
	db := setupTestDB(t)
	defer db.Close()
	mustExec(t, db, `INSERT INTO events (id, slug, title, url) VALUES (1, 'e', 'Event', 'https://x')`)
	mustExec(t, db, `INSERT INTO notifications (event_id, status, attempted_at, triggered_by) VALUES (1, 'sent', '2026-08-01T10:00:00Z', 'scraper')`)
	mustExec(t, db, `INSERT INTO notifications (event_id, status, attempted_at, triggered_by) VALUES (1, 'failed', '2026-08-02T10:00:00Z', 'scraper')`)
	mustExec(t, db, `INSERT INTO notifications (event_id, status, attempted_at, triggered_by, channel) VALUES (1, 'sent', '2026-08-03T10:00:00Z', 'scraper', 'email')`)

	byEvent, err := listNotificationsByEvent(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	// Newest first; the email invite is not listed.
	want := []string{"failed", "sent"}
	var statuses []string
	for _, n := range byEvent[1] {
		statuses = append(statuses, n.Status)
	}
	if !slices.Equal(statuses, want) {
		t.Errorf("statuses = %v, want %v", statuses, want)
	}
}

// The dashboard expects a list, not null.
func TestAnEventWithoutNotificationsHasAnEmptyList(t *testing.T) {
	db := setupTestDB(t)
	defer db.Close()
	mustExec(t, db, `INSERT INTO events (id, slug, title, url) VALUES (1, 'e', 'Event', 'https://x')`)
	got := visibleEvent(t, db, 1, time.Now()).Notifications
	if got == nil || len(got) != 0 {
		t.Fatalf("Notifications = %#v; want an empty, non-nil slice", got)
	}
}

func TestNotificationQueriesStopOnACancelledContext(t *testing.T) {
	db := setupTestDB(t)
	defer db.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := listNotificationsByEvent(ctx, db); err == nil {
		t.Error("listNotificationsByEvent with a cancelled context: want an error")
	}
}
