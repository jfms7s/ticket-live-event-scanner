package deliver

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	"github.com/jfms7s/ticket-live-event-scanner/internal/event"
	"github.com/jfms7s/ticket-live-event-scanner/internal/outbox"
	"github.com/jfms7s/ticket-live-event-scanner/internal/store"
)

// A change alert is delivered as one, and the dashboard's Retry sends the
// same alert again until it has gone out.
func TestChangeAlertIsDeliveredAndRetried(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, store.Options{Path: filepath.Join(t.TempDir(), "x.db"), AllowEmpty: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	q := &outbox.Queue{DB: db}
	mustExec(t, db, `INSERT INTO events (id, slug, title, venue, event_date, url, purchased) VALUES (1, 's', 'T', 'V', '2030-01-01', 'u', 1)`)
	queued, err := q.ApplyChange(ctx, event.Changed{EventID: 1, Kind: event.ChangeDate, OldDate: "2030-01-01", NewDate: "2030-01-15"})
	if err != nil || !queued {
		t.Fatalf("ApplyChange = %v, %v", queued, err)
	}

	var sent []event.Changed
	var announced int
	fail := true
	p := New(db, Senders{
		Telegram: func(context.Context, event.Discovered) (string, error) { announced++; return "1", nil },
		Change: func(_ context.Context, c event.Changed) (string, error) {
			sent = append(sent, c)
			if fail {
				return "", errors.New("boom")
			}
			return "2", nil
		},
	}, 0)
	deliver := func() {
		t.Helper()
		if _, err := p.ProcessDue(ctx); err != nil {
			t.Fatal(err)
		}
	}
	retry := func() {
		t.Helper()
		if err := q.EnqueueRetry(ctx, 1); err != nil {
			t.Fatal(err)
		}
		deliver()
	}

	deliver()
	fail = false
	retry() // the alert has not gone out: the same one again
	want := event.Changed{EventID: 1, Kind: event.ChangeDate, Title: "T", Venue: "V", URL: "u",
		OldDate: "2030-01-01", NewDate: "2030-01-15", Purchased: true}
	if len(sent) != 2 || sent[0] != want || sent[1] != want || announced != 0 {
		t.Fatalf("sent %+v, announced %d", sent, announced)
	}

	retry() // it went out: Retry announces the event, as before
	if len(sent) != 2 || announced != 1 {
		t.Errorf("after a sent alert: sent %d, announced %d", len(sent), announced)
	}
}

func mustExec(t *testing.T, db *sql.DB, query string) {
	t.Helper()
	if _, err := db.Exec(query); err != nil {
		t.Fatal(err)
	}
}

// A change row that can't be read is a failed attempt, not an announcement.
func TestUnreadableChangeIsNotAnnounced(t *testing.T) {
	f := newFixture(t)
	mustExec(t, f.db, `INSERT INTO events (id, slug, title, url) VALUES (1, 's', 't', 'u')`)
	p := f.poller(Senders{Telegram: (&tg{}).send})
	send, _ := p.sender(row{channel: outbox.ChannelTelegram, changeID: sql.NullInt64{Int64: 9, Valid: true}})
	if _, err := send(context.Background(), 1); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("send = %v, want the missing change", err)
	}
}
