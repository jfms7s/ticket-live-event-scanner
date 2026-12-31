package outbox

import (
	"context"
	"database/sql"
	"testing"

	"github.com/jfms7s/ticket-live-event-scanner/internal/event"
)

// oneEvent is a queue over a database holding event 1.
func oneEvent(t *testing.T) (*sql.DB, *Queue) {
	t.Helper()
	q := newQueue(t)
	if _, err := q.DB.Exec(`INSERT INTO events (id, slug, title, url, event_date) VALUES (1, 's', 't', 'u', '2030-01-01')`); err != nil {
		t.Fatal(err)
	}
	return q.DB, q
}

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
			_, q := oneEvent(t)
			var woken int
			q.Nudge = func() { woken++ }
			for _, c := range changes {
				if _, err := q.ApplyChange(ctx, c); err != nil {
					t.Fatal(err)
				}
			}
			if woken != 1 {
				t.Errorf("poller woken %d times, want once", woken)
			}
			requireRetry(t, q, name == "unsent")
		})
	}
}

// requireRetry retries event 1 and checks whether it announces a change.
func requireRetry(t *testing.T, q *Queue, change bool) {
	t.Helper()
	if err := q.EnqueueRetry(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	var changeID sql.NullInt64
	if err := q.DB.QueryRow(`SELECT change_id FROM notifications WHERE triggered_by = 'manual-retry'`).Scan(&changeID); err != nil {
		t.Fatal(err)
	}
	if changeID.Valid != change {
		t.Errorf("retry announces change %v", changeID)
	}
}

// A newer move that cannot withdraw the unsent alert saves nothing.
func TestApplyChangeKeepsTheAlertItCannotWithdraw(t *testing.T) {
	ctx := context.Background()
	db, q := oneEvent(t)
	move := func(from, to string) error {
		_, err := q.ApplyChange(ctx, event.Changed{EventID: 1, Kind: event.ChangeDate, OldDate: from, NewDate: to})
		return err
	}
	if err := move("2030-01-01", "2030-01-15"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TRIGGER refuse BEFORE DELETE ON notifications BEGIN SELECT RAISE(ABORT, 'disk full'); END`); err != nil {
		t.Fatal(err)
	}
	if err := move("2030-01-15", "2030-01-20"); err == nil {
		t.Error("ApplyChange kept an untrue alert")
	}
}

// A change that cannot be saved whole is reported and leaves nothing behind.
func TestApplyChangeSavesAllOrNothing(t *testing.T) {
	ctx := context.Background()
	db, q := oneEvent(t)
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
