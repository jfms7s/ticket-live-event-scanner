package api

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/jfms7s/ticket-live-event-scanner/internal/webui/repository"
)

func TestListEventsEmpty(t *testing.T) {
	_, srv := plainServer(t)
	var events []repository.EventResponse
	getJSON(t, srv, "/api/events", &events)
	if len(events) != 0 {
		t.Fatalf("Expected 0 events, got %d", len(events))
	}
}

func TestGetEventFound(t *testing.T) {
	app, srv := plainServer(t)
	insertEvent(t, app.db, 98164, "auchan-live-academia-maia-98164")
	var ev repository.EventResponse
	getJSON(t, srv, "/api/events/98164", &ev)
	if ev.ID != 98164 {
		t.Fatalf("Expected event ID 98164, got %d", ev.ID)
	}
}

// TestEventRequestErrors covers the 4xx answers of the event routes.
func TestEventRequestErrors(t *testing.T) {
	_, srv := plainServer(t)
	for _, c := range []struct {
		name, method, path, body string
		want                     int
	}{
		{"get unknown", http.MethodGet, "/api/events/99999", "", http.StatusNotFound},
		{"list bad status", http.MethodGet, "/api/events?status=bogus", "", http.StatusBadRequest},
		{"get bad id", http.MethodGet, "/api/events/not-a-number", "", http.StatusBadRequest},
		{"retrigger unknown", http.MethodPost, "/api/events/99999/retrigger", "", http.StatusNotFound},
		{"retrigger bad id", http.MethodPost, "/api/events/x/retrigger", "", http.StatusBadRequest},
		{"purchased unknown", http.MethodPatch, "/api/events/99999/purchased", `{"purchased":true}`, http.StatusNotFound},
		{"purchased bad id", http.MethodPatch, "/api/events/x/purchased", `{"purchased":true}`, http.StatusBadRequest},
		{"purchased bad body", http.MethodPatch, "/api/events/1/purchased", `nope`, http.StatusBadRequest},
		{"delete unknown", http.MethodDelete, "/api/events/99999", "", http.StatusNotFound},
		{"delete bad id", http.MethodDelete, "/api/events/x", "", http.StatusBadRequest},
	} {
		t.Run(c.name, func(t *testing.T) { expectStatus(t, srv, c.method, c.path, c.body, c.want) })
	}
}

// TestEventRoutesAnswer500WhenTheDatabaseFails covers the internal-error
// answer of every event route.
func TestEventRoutesAnswer500WhenTheDatabaseFails(t *testing.T) {
	app, srv := plainServer(t)
	insertEvent(t, app.db, 1, "e-1")
	app.db.Close()
	for _, c := range []struct{ method, path, body string }{
		{http.MethodGet, "/api/events", ""},
		{http.MethodGet, "/api/events/1", ""},
		{http.MethodPost, "/api/events/1/retrigger", ""},
		{http.MethodPatch, "/api/events/1/purchased", `{"purchased":true}`},
		{http.MethodDelete, "/api/events/1", ""},
		{http.MethodGet, "/api/notifications", ""},
	} {
		t.Run(c.method+" "+c.path, func(t *testing.T) {
			code, body := send(t, srv, c.method, c.path, c.body)
			if code != http.StatusInternalServerError || !strings.Contains(body, "internal server error") {
				t.Fatalf("= %d %s, want 500 internal server error", code, body)
			}
		})
	}
}

// TestListEventsActiveFinishedFilter tests that ?status=active and
// ?status=finished correctly partition events by event_date relative to now.
func TestListEventsActiveFinishedFilter(t *testing.T) {
	app, srv := plainServer(t)
	insertEvent(t, app.db, 1, "past-event-1")
	insertEvent(t, app.db, 2, "future-event-2")
	for id, date := range map[int]string{1: "2000-01-01", 2: "2999-01-01"} {
		if _, err := app.db.Exec(`UPDATE events SET event_date = ? WHERE id = ?`, date, id); err != nil {
			t.Fatal(err)
		}
	}

	for status, wantID := range map[string]int64{"active": 2, "finished": 1} {
		var events []repository.EventResponse
		getJSON(t, srv, "/api/events?status="+status, &events)
		if len(events) != 1 || events[0].ID != wantID {
			t.Fatalf("Expected exactly event id=%d for status=%s, got %+v", wantID, status, events)
		}
	}
}

// TestRetriggerSuccess tests successfully triggering a retry.
func TestRetriggerSuccess(t *testing.T) {
	app, srv := plainServer(t)
	insertEvent(t, app.db, 98164, "auchan-live-academia-maia-98164")

	code, body := send(t, srv, http.MethodPost, "/api/events/98164/retrigger", "")
	if code != http.StatusAccepted {
		t.Fatalf("Expected status 202, got %d %s", code, body)
	}
	if !strings.Contains(body, `"status":"pending"`) || !strings.Contains(body, `"event_id":98164`) {
		t.Fatalf("Unexpected body %s", body)
	}
	// A Telegram notification was queued.
	if n := queued(t, app.db, "telegram"); n != 1 {
		t.Fatalf("Expected 1 queued notification, got %d", n)
	}
}

// TestSetPurchasedSuccess tests marking an existing event as purchased and un-purchased.
func TestSetPurchasedSuccess(t *testing.T) {
	app, srv := plainServer(t)
	insertEvent(t, app.db, 98164, "test-event")

	for _, c := range []struct {
		purchased bool
		wantEmail int
	}{
		// Marking purchased=true queues a calendar-invite email; un-purchasing
		// queues nothing further.
		{true, 1},
		{false, 1},
	} {
		expectStatus(t, srv, http.MethodPatch, "/api/events/98164/purchased", fmt.Sprintf(`{"purchased":%t}`, c.purchased), http.StatusOK)
		var ev repository.EventResponse
		getJSON(t, srv, "/api/events/98164", &ev)
		if ev.Purchased != c.purchased {
			t.Fatalf("Expected purchased=%t after PATCH, got %t", c.purchased, ev.Purchased)
		}
		if n := queued(t, app.db, "email"); n != c.wantEmail {
			t.Fatalf("Expected %d queued invite after purchased=%t, got %d", c.wantEmail, c.purchased, n)
		}
	}
}

// TestDeleteEventHidesIt tests that DELETE (the dashboard's Remove) hides
// the event from the API but keeps its row and notifications, which the
// scraper relies on to not notify it again.
func TestDeleteEventHidesIt(t *testing.T) {
	app, srv := plainServer(t)
	db := app.db
	insertEvent(t, db, 98164, "test-event")
	if _, err := db.Exec(`
		INSERT INTO notifications (event_id, status, triggered_by, attempted_at)
		VALUES (?, 'sent', 'scraper', ?)
	`, 98164, "2026-08-17T10:00:00Z"); err != nil {
		t.Fatalf("Failed to insert notification: %v", err)
	}

	expectStatus(t, srv, http.MethodDelete, "/api/events/98164", "", http.StatusNoContent)
	expectStatus(t, srv, http.MethodGet, "/api/events/98164", "", http.StatusNotFound)

	var notifCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM notifications WHERE event_id = ?`, 98164).Scan(&notifCount); err != nil {
		t.Fatalf("Failed to count notifications: %v", err)
	}
	if notifCount != 1 {
		t.Fatalf("Expected the notification to be kept, found %d", notifCount)
	}

	var hidden bool
	if err := db.QueryRow(`SELECT hidden FROM events WHERE id = ?`, 98164).Scan(&hidden); err != nil {
		t.Fatalf("Expected the event row to be kept: %v", err)
	}
	if !hidden {
		t.Fatal("Expected the kept event row to be hidden")
	}

	var listed []map[string]any
	getJSON(t, srv, "/api/events", &listed)
	if len(listed) != 0 {
		t.Fatalf("Expected GET /api/events to exclude the hidden event, got %v", listed)
	}

	// A second DELETE finds nothing.
	expectStatus(t, srv, http.MethodDelete, "/api/events/98164", "", http.StatusNotFound)
}

// TestSetPurchasedRejectsOversizedBody checks the PATCH body is capped: a
// 2 KiB body that would otherwise decode fine is refused and changes nothing.
func TestSetPurchasedRejectsOversizedBody(t *testing.T) {
	app, srv := plainServer(t)
	insertEvent(t, app.db, 98165, "big-body")

	body := `{"purchased":true,"pad":"` + strings.Repeat("x", 2048) + `"}`
	expectStatus(t, srv, http.MethodPatch, "/api/events/98165/purchased", body, http.StatusBadRequest)

	var purchased bool
	if err := app.db.QueryRow(`SELECT purchased FROM events WHERE id = ?`, 98165).Scan(&purchased); err != nil {
		t.Fatalf("Failed to read purchased: %v", err)
	}
	if purchased {
		t.Fatal("Expected purchased to stay false after an oversized body")
	}
	if n := queued(t, app.db, "email"); n != 0 {
		t.Fatalf("Expected no queued invite, got %d", n)
	}
}
