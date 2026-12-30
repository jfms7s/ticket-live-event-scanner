package outbox

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/jfms7s/ticket-live-event-scanner/internal/event"
	"github.com/jfms7s/ticket-live-event-scanner/internal/store"
)

// Retry never re-sends an alert a later change has made untrue: it announces
// the event instead.
func TestRetryDoesNotResendASupersededAlert(t *testing.T) {
	moved := event.Changed{EventID: 1, Kind: event.ChangeDate, OldDate: "2030-01-01", NewDate: "2030-01-15"}
	gone := event.Changed{EventID: 1, Kind: event.ChangeRemoved, OldDate: "2030-01-01"}
	for name, changes := range map[string][]event.Changed{
		"listed again": {gone, {EventID: 1, Kind: event.ChangeBack}},
		"unsent":       {moved},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			db, err := store.Open(ctx, store.Options{Path: filepath.Join(t.TempDir(), "x.db"), AllowEmpty: true})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { db.Close() })
			var woken int
			q := &Queue{DB: db, Nudge: func() { woken++ }}
			if _, err := db.Exec(`INSERT INTO events (id, slug, title, url, event_date) VALUES (1, 's', 't', 'u', '2030-01-01')`); err != nil {
				t.Fatal(err)
			}
			for _, c := range changes {
				if _, err := q.ApplyChange(ctx, c); err != nil {
					t.Fatal(err)
				}
			}
			if woken != 1 {
				t.Errorf("poller woken %d times, want once", woken)
			}
			if err := q.EnqueueRetry(ctx, 1); err != nil {
				t.Fatal(err)
			}
			var changeID sql.NullInt64
			if err := db.QueryRow(`SELECT change_id FROM notifications WHERE triggered_by = 'manual-retry'`).Scan(&changeID); err != nil {
				t.Fatal(err)
			}
			if changeID.Valid != (name == "unsent") {
				t.Errorf("retry announces change %v", changeID)
			}
		})
	}
}

// A change that cannot be saved whole is reported and leaves nothing behind.
func TestApplyChangeSavesAllOrNothing(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, store.Options{Path: filepath.Join(t.TempDir(), "x.db"), AllowEmpty: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	q := &Queue{DB: db}
	if _, err := db.Exec(`INSERT INTO events (id, slug, title, url, event_date) VALUES (1, 's', 't', 'u', '2030-01-01')`); err != nil {
		t.Fatal(err)
	}
	moved := event.Changed{EventID: 1, Kind: event.ChangeDate, OldDate: "2030-01-01", NewDate: "2030-01-15"}
	for _, refuse := range []string{
		`BEFORE INSERT ON event_changes`,
		`BEFORE UPDATE ON events`,
		`BEFORE INSERT ON notifications`,
	} {
		if _, err := db.Exec(`CREATE TRIGGER refuse ` + refuse + ` BEGIN SELECT RAISE(ABORT, 'disk full'); END`); err != nil {
			t.Fatal(err)
		}
		if queued, err := q.ApplyChange(ctx, moved); err == nil || queued {
			t.Errorf("%s: ApplyChange = %v, %v; want an error", refuse, queued, err)
		}
		var rows int
		if err := db.QueryRow(`SELECT (SELECT COUNT(*) FROM event_changes) + (SELECT COUNT(*) FROM notifications)
			+ (SELECT COUNT(*) FROM events WHERE event_date <> '2030-01-01')`).Scan(&rows); err != nil || rows != 0 {
			t.Errorf("%s: %d rows saved, %v", refuse, rows, err)
		}
		if _, err := db.Exec(`DROP TRIGGER refuse`); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()
	if _, err := q.ApplyChange(ctx, moved); err == nil {
		t.Error("ApplyChange on a closed database = nil error")
	}
}
