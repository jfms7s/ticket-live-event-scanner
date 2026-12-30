package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/jfms7s/ticket-live-event-scanner/internal/outbox"
	"github.com/jfms7s/ticket-live-event-scanner/internal/store"
	"github.com/jfms7s/ticket-live-event-scanner/internal/webui/repository"
)

// setupTestDB creates a migrated, file-based SQLite database in a temp dir.
func setupTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := store.Open(context.Background(), store.Options{Path: filepath.Join(t.TempDir(), "test.db"), AllowEmpty: true})
	if err != nil {
		t.Fatalf("Failed to open test database: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// plainServer serves the API mux (no custom-header check) over a fresh
// database.
func plainServer(t *testing.T) (*App, *httptest.Server) {
	t.Helper()
	db := setupTestDB(t)
	app := &App{db: db, queue: &outbox.Queue{DB: db}}
	srv := httptest.NewServer(app.NewMux())
	t.Cleanup(srv.Close)
	return app, srv
}

// insertEvent adds a minimal event.
func insertEvent(t *testing.T, db *sql.DB, id int64, slug string) {
	t.Helper()
	if _, err := db.Exec(`
		INSERT INTO events (id, slug, title, url, discovered_at)
		VALUES (?, ?, ?, 'http://example.com', '2026-08-17T09:00:00Z')
	`, id, slug, "Title "+slug); err != nil {
		t.Fatalf("Failed to insert test event %d: %v", id, err)
	}
}

// storedEvent reads a visible event back from the database.
func storedEvent(t *testing.T, db *sql.DB, id int64) *repository.EventResponse {
	t.Helper()
	events, err := repository.ListEvents(context.Background(), db, "", time.Now())
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	for i := range events {
		if events[i].ID == id {
			return &events[i]
		}
	}
	t.Fatalf("event %d is not listed", id)
	return nil
}

// getJSON GETs path, requires 200 and decodes the body into out.
func getJSON(t *testing.T, srv *httptest.Server, path string, out any) {
	t.Helper()
	code, body := send(t, srv, http.MethodGet, path, "")
	if code != http.StatusOK {
		t.Fatalf("GET %s = %d %s, want 200", path, code, body)
	}
	if err := json.Unmarshal([]byte(body), out); err != nil {
		t.Fatalf("GET %s: decode %q: %v", path, body, err)
	}
}

// expectStatus sends the request and requires the status.
func expectStatus(t *testing.T, srv *httptest.Server, method, path, body string, want int) {
	t.Helper()
	if code, resp := send(t, srv, method, path, body); code != want {
		t.Fatalf("%s %s = %d %s, want %d", method, path, code, resp, want)
	}
}

// queued counts the notifications queued for a channel, whatever their
// state.
func queued(t *testing.T, db *sql.DB, channel string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM notifications WHERE channel = ?`, channel).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
