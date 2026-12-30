package repository

import (
	"context"
	"slices"
	"testing"
)

func TestNotificationsAreNewestFirstAndHideInvites(t *testing.T) {
	db := setupTestDB(t)
	defer db.Close()
	mustExec(t, db, `INSERT INTO events (id, slug, title, url) VALUES (1, 'e', 'Event', 'https://x')`)
	mustExec(t, db, `INSERT INTO notifications (event_id, status, attempted_at, triggered_by) VALUES (1, 'sent', '2026-08-01T10:00:00Z', 'scraper')`)
	mustExec(t, db, `INSERT INTO notifications (event_id, status, attempted_at, triggered_by) VALUES (1, 'failed', '2026-08-02T10:00:00Z', 'scraper')`)
	mustExec(t, db, `INSERT INTO notifications (event_id, status, attempted_at, triggered_by, channel) VALUES (1, 'sent', '2026-08-03T10:00:00Z', 'scraper', 'email')`)

	forEvent, err := GetNotificationsForEvent(context.Background(), db, 1)
	if err != nil {
		t.Fatal(err)
	}
	byEvent, err := listNotificationsByEvent(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	// Newest first; the email invite is not listed.
	want := []string{"failed", "sent"}
	for name, got := range map[string][]NotificationInEventResponse{"GetNotificationsForEvent": forEvent, "listNotificationsByEvent": byEvent[1]} {
		var statuses []string
		for _, n := range got {
			statuses = append(statuses, n.Status)
		}
		if !slices.Equal(statuses, want) {
			t.Errorf("%s statuses = %v, want %v", name, statuses, want)
		}
	}
}

func TestGetNotificationsForEventIsEmptyWithoutNotifications(t *testing.T) {
	db := setupTestDB(t)
	defer db.Close()
	got, err := GetNotificationsForEvent(context.Background(), db, 1)
	if err != nil || got == nil || len(got) != 0 {
		t.Fatalf("GetNotificationsForEvent = %#v, %v; want an empty, non-nil slice", got, err)
	}
}

func TestNotificationQueriesStopOnACancelledContext(t *testing.T) {
	db := setupTestDB(t)
	defer db.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := GetNotificationsForEvent(ctx, db, 1); err == nil {
		t.Error("GetNotificationsForEvent with a cancelled context: want an error")
	}
}
