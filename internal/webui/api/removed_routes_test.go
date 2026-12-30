package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/fstest"

	"github.com/jfms7s/ticket-live-event-scanner/internal/webui/static"
)

// The single-event and notification-list reads are not part of the API.
// Without the dashboard, the event path still has a DELETE route, hence 405.
// With it, the GET catch-all takes both paths and answers 404.
func TestRemovedReadRoutes(t *testing.T) {
	db := setupTestDB(t)
	insertEvent(t, db, 98164, "test-event")

	bare := NewApp(db, nil)
	withDashboard := NewApp(db, nil)
	withDashboard.SetStatic(static.Handler(fstest.MapFS{"index.html": {Data: []byte("<html>dash</html>")}}))

	for _, c := range []struct {
		name, path string
		app        *App
		want       int
	}{
		{"event", "/api/events/98164", bare, http.StatusMethodNotAllowed},
		{"notifications", "/api/notifications", bare, http.StatusNotFound},
		{"event with dashboard", "/api/events/98164", withDashboard, http.StatusNotFound},
		{"notifications with dashboard", "/api/notifications", withDashboard, http.StatusNotFound},
	} {
		t.Run(c.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c.app.NewMux().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, c.path, nil))
			if rec.Code != c.want {
				t.Errorf("GET %s = %d %s, want %d", c.path, rec.Code, rec.Body.String(), c.want)
			}
		})
	}
}
