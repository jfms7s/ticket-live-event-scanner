package repository

import (
	"context"
	"testing"
)

func TestListNotificationsFiltersByStatusAndHidesInvites(t *testing.T) {
	db := setupTestDB(t)
	defer db.Close()
	mustExec(t, db, `INSERT INTO events (id, slug, title, url) VALUES (1, 'e', 'Event', 'https://x')`)
	mustExec(t, db, `INSERT INTO notifications (event_id, status, attempted_at, triggered_by) VALUES (1, 'sent', '2026-08-01T10:00:00Z', 'scraper')`)
	mustExec(t, db, `INSERT INTO notifications (event_id, status, attempted_at, triggered_by) VALUES (1, 'failed', '2026-08-02T10:00:00Z', 'scraper')`)
	mustExec(t, db, `INSERT INTO notifications (event_id, status, attempted_at, triggered_by, channel) VALUES (1, 'sent', '2026-08-03T10:00:00Z', 'scraper', 'email')`)

	for _, c := range []struct {
		status string
		want   []string // statuses, newest first
	}{
		{"", []string{"failed", "sent"}}, // the email invite is not listed
		{"failed", []string{"failed"}},
		{"pending", []string{}},
	} {
		got, err := ListNotifications(context.Background(), db, c.status)
		if err != nil || got == nil || len(got) != len(c.want) {
			t.Fatalf("ListNotifications(%q) = %#v, %v; want statuses %v", c.status, got, err, c.want)
		}
		for i, n := range got {
			if n.Status != c.want[i] {
				t.Errorf("ListNotifications(%q)[%d] = %q, want %q", c.status, i, n.Status, c.want[i])
			}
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
	if _, err := ListNotifications(ctx, db, ""); err == nil {
		t.Error("ListNotifications with a cancelled context: want an error")
	}
	if _, err := GetNotificationsForEvent(ctx, db, 1); err == nil {
		t.Error("GetNotificationsForEvent with a cancelled context: want an error")
	}
}
