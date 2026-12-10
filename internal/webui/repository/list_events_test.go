package repository

import (
	"context"
	"reflect"
	"testing"
	"time"
)

func TestListEventsAttachesEachEventsOwnNotificationsNewestFirst(t *testing.T) {
	db := setupTestDB(t)
	defer db.Close()

	for i, id := range []int64{1, 2, 3} {
		mustExec(t, db, `INSERT INTO events (id, slug, title, url, event_date, discovered_at) VALUES (?, ?, ?, ?, ?, ?)`,
			id, "e", "Event", "https://x", "2030-01-01", time.Date(2026, 8, 1+i, 0, 0, 0, 0, time.UTC).Format(time.RFC3339))
	}
	for _, n := range []struct {
		event int64
		at    string
		msg   string
	}{
		{1, "2026-08-01T10:00:00Z", "old"},
		{1, "2026-08-02T10:00:00Z", "new"},
		{3, "2026-08-03T10:00:00Z", "only"},
	} {
		mustExec(t, db, `INSERT INTO notifications (event_id, status, telegram_message_id, attempted_at, triggered_by) VALUES (?, 'sent', ?, ?, 'scraper')`,
			n.event, n.msg, n.at)
	}

	events, err := ListEvents(context.Background(), db, "", time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	got := map[int64][]string{}
	for _, e := range events {
		if e.Notifications == nil {
			t.Errorf("event %d: notifications is nil, want empty slice", e.ID)
		}
		for _, n := range e.Notifications {
			got[e.ID] = append(got[e.ID], *n.TelegramMessageID)
		}
	}
	want := map[int64][]string{1: {"new", "old"}, 3: {"only"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("notifications per event = %v, want %v (event 2 none)", got, want)
	}
}

func TestListEventsFiltersByStatus(t *testing.T) {
	db := setupTestDB(t)
	defer db.Close()
	mustExec(t, db, `INSERT INTO events (id, slug, title, url, event_date) VALUES (1, 'a', 'A', 'https://x', '2026-01-01')`)
	mustExec(t, db, `INSERT INTO events (id, slug, title, url, event_date) VALUES (2, 'b', 'B', 'https://x', '2030-01-01')`)
	now := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)

	for status, wantID := range map[string]int64{"finished": 1, "active": 2} {
		events, err := ListEvents(context.Background(), db, status, now)
		if err != nil || len(events) != 1 || events[0].ID != wantID {
			t.Errorf("ListEvents(%q) = %v, %v; want only event %d", status, events, err, wantID)
		}
	}
	events, err := ListEvents(context.Background(), db, "finished", now.AddDate(-10, 0, 0))
	if err != nil || events == nil || len(events) != 0 {
		t.Errorf("ListEvents with no match = %#v, %v; want an empty, non-nil slice", events, err)
	}
}
