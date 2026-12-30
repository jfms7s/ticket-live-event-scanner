package api

import (
	"encoding/json"
	"net/http"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/jfms7s/ticket-live-event-scanner/internal/webui/repository"
)

// The JSON field names below are the contract with the dashboard: the
// frontend reads them through the hand-written interfaces in
// web/frontend/src/types.ts (Event, Notification). Renaming, adding or
// removing a field here means updating types.ts in the same change.

var wantEventKeys = []string{
	"category", "discovered_at", "event_date", "hub_slug", "id", "image_url", "invite_error",
	"invite_status", "notifications", "purchased", "slug", "status", "title", "url", "venue",
}

var wantNotificationKeys = []string{
	"attempted_at", "confirmed_at", "error", "id", "status", "telegram_message_id", "triggered_by",
}

func sortedKeys(m map[string]json.RawMessage) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func TestEventJSONContract(t *testing.T) {
	s := func(v string) *string { return &v }
	ev := repository.EventResponse{
		ID: 1, Slug: "s", Title: "t", Venue: s("v"), Category: s("c"), EventDate: s("2026-01-01"),
		URL: "u", ImageURL: s("i"), DiscoveredAt: "2026-01-01T00:00:00Z", Status: "active",
		Notifications: []repository.NotificationInEventResponse{{ID: 2, Status: "sent", AttemptedAt: "a", TriggeredBy: "scraper"}},
	}
	raw, err := json.Marshal(ev)
	if err != nil {
		t.Fatal(err)
	}

	var event map[string]json.RawMessage
	if err := json.Unmarshal(raw, &event); err != nil {
		t.Fatal(err)
	}
	if got := sortedKeys(event); !reflect.DeepEqual(got, wantEventKeys) {
		t.Errorf("event JSON keys = %v, want %v (update web/frontend/src/types.ts too)", got, wantEventKeys)
	}

	var notifs []map[string]json.RawMessage
	if err := json.Unmarshal(event["notifications"], &notifs); err != nil || len(notifs) != 1 {
		t.Fatalf("notifications = %s (err %v)", event["notifications"], err)
	}
	if got := sortedKeys(notifs[0]); !reflect.DeepEqual(got, wantNotificationKeys) {
		t.Errorf("notification JSON keys = %v, want %v (update web/frontend/src/types.ts too)", got, wantNotificationKeys)
	}
}

func TestErrorResponsesAreJSON(t *testing.T) {
	_, server := plainServer(t)

	cases := []struct {
		method    string
		path      string
		body      string
		status    int
		wantError string
	}{
		{http.MethodPatch, "/api/events/abc/purchased", `{"purchased":true}`, http.StatusBadRequest, "invalid event ID"},
		{http.MethodDelete, "/api/events/999", "", http.StatusNotFound, "event not found"},
		{http.MethodGet, "/api/events?status=bogus", "", http.StatusBadRequest, "status must be 'active' or 'finished'"},
	}
	for _, tc := range cases {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			req, err := http.NewRequest(tc.method, server.URL+tc.path, strings.NewReader(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()

			if resp.StatusCode != tc.status {
				t.Errorf("status = %d, want %d", resp.StatusCode, tc.status)
			}
			if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
				t.Errorf("Content-Type = %q, want application/json", ct)
			}
			var body struct {
				Error string `json:"error"`
			}
			if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
				t.Fatalf("decode error body: %v", err)
			}
			if body.Error != tc.wantError {
				t.Errorf("error = %q, want %q", body.Error, tc.wantError)
			}
		})
	}
}
