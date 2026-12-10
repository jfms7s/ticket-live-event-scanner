package api

import (
	"net/http"
	"testing"

	"github.com/jfms7s/ticket-live-event-scanner/internal/webui/repository"
)

// TestListNotificationsInvalidStatus tests that an unrecognized notification
// status filter is rejected.
func TestListNotificationsInvalidStatus(t *testing.T) {
	_, srv := plainServer(t)
	expectStatus(t, srv, http.MethodGet, "/api/notifications?status=bogus", "", http.StatusBadRequest)
}

// TestListNotifications tests the notifications endpoint.
func TestListNotifications(t *testing.T) {
	app, srv := plainServer(t)
	insertEvent(t, app.db, 98164, "test-event")

	// Notifications with different statuses.
	for _, q := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO notifications (event_id, status, telegram_message_id, attempted_at, confirmed_at, triggered_by)
			VALUES (?, ?, ?, ?, ?, ?)`, []any{98164, "sent", "1337", "2026-08-17T10:00:00Z", "2026-08-17T10:01:00Z", "scraper"}},
		{`INSERT INTO notifications (event_id, status, error, attempted_at, confirmed_at, triggered_by)
			VALUES (?, ?, ?, ?, ?, ?)`, []any{98164, "failed", "Telegram error", "2026-08-17T11:00:00Z", "2026-08-17T11:01:00Z", "manual-retry"}},
	} {
		if _, err := app.db.Exec(q.query, q.args...); err != nil {
			t.Fatalf("Failed to insert %v notification: %v", q.args[1], err)
		}
	}

	var notifs []repository.NotificationResponse
	getJSON(t, srv, "/api/notifications", &notifs)
	if len(notifs) != 2 {
		t.Fatalf("Expected 2 notifications, got %d", len(notifs))
	}

	var sent []repository.NotificationResponse
	getJSON(t, srv, "/api/notifications?status=sent", &sent)
	if len(sent) != 1 || sent[0].Status != "sent" {
		t.Fatalf("Expected 1 sent notification, got %+v", sent)
	}
}
