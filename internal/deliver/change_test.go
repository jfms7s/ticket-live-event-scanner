package deliver

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/jfms7s/ticket-live-event-scanner/internal/event"
	"github.com/jfms7s/ticket-live-event-scanner/internal/outbox"
)

// changeFixture has two stored events, 1 and 2, and a poller that records the
// change alerts it sends. fail makes the next send fail.
type changeFixture struct {
	*fixture
	p         *Poller
	sent      []event.Changed
	announced int
	fail      bool
	// during runs inside a send, before it returns.
	during func()
}

func newChangeFixture(t *testing.T) *changeFixture {
	t.Helper()
	f := &changeFixture{fixture: newFixture(t)}
	mustExec(t, f.db, `INSERT INTO events (id, slug, title, venue, event_date, url, purchased)
		VALUES (1, 's', 'T', 'V', '2030-01-01', 'u', 1), (2, 's', 'T2', 'V', '2030-01-01', 'u', 0)`)
	f.p = f.poller(Senders{
		Telegram: func(context.Context, event.Discovered) (string, error) { f.announced++; return "1", nil },
		Change: func(_ context.Context, c event.Changed) (string, error) {
			if f.during != nil {
				f.during()
			}
			if f.fail {
				f.fail = false
				return "", errors.New("boom")
			}
			f.sent = append(f.sent, c)
			return "2", nil
		},
	})
	return f
}

func (f *changeFixture) apply(t *testing.T, c event.Changed) {
	t.Helper()
	if _, err := f.q.ApplyChange(context.Background(), c); err != nil {
		t.Fatal(err)
	}
}

func (f *changeFixture) deliver(t *testing.T) {
	t.Helper()
	if _, err := f.p.ProcessDue(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func gone(id int64) event.Changed {
	return event.Changed{EventID: id, Kind: event.ChangeRemoved, OldDate: "2030-01-01"}
}

func move(from, to string) event.Changed {
	return event.Changed{EventID: 1, Kind: event.ChangeDate, OldDate: from, NewDate: to}
}

// A change alert is delivered as one, and the dashboard's Retry sends the
// same alert again until it has gone out.
func TestChangeAlertIsDeliveredAndRetried(t *testing.T) {
	f := newChangeFixture(t)
	retry := func() {
		t.Helper()
		if err := f.q.EnqueueRetry(context.Background(), 1); err != nil {
			t.Fatal(err)
		}
		f.deliver(t)
	}
	f.apply(t, move("2030-01-01", "2030-01-15"))
	f.fail = true
	f.deliver(t)
	retry() // the alert has not gone out: the same one again
	want := event.Changed{EventID: 1, Kind: event.ChangeDate, Title: "T", Venue: "V", URL: "u",
		OldDate: "2030-01-01", NewDate: "2030-01-15", Purchased: true}
	if len(f.sent) != 1 || f.sent[0] != want || f.announced != 0 {
		t.Fatalf("sent %+v, announced %d", f.sent, f.announced)
	}

	retry() // it went out: Retry announces the event, as before
	if len(f.sent) != 1 || f.announced != 1 {
		t.Errorf("after a sent alert: sent %d, announced %d", len(f.sent), f.announced)
	}
}

// Point 5: the poller had already selected the alert that is then withdrawn.
func TestAlertWithdrawnAfterSelectionIsNotSent(t *testing.T) {
	f := newChangeFixture(t)
	f.apply(t, gone(1))
	f.apply(t, gone(2))
	f.during = func() {
		f.during = nil
		f.apply(t, event.Changed{EventID: 2, Kind: event.ChangeBack})
	}
	f.deliver(t)
	if len(f.sent) != 1 || f.sent[0].EventID != 1 {
		t.Errorf("sent %+v, want only event 1", f.sent)
	}
}

// Point 6: a newer date alert replaces the unsent one, from the last date
// people were told.
func TestNewerDateAlertReplacesTheUnsentOne(t *testing.T) {
	f := newChangeFixture(t)
	f.apply(t, move("2030-01-01", "2030-01-15"))
	f.fail = true
	f.deliver(t)
	f.apply(t, move("2030-01-15", "2030-01-20"))
	f.deliver(t)
	f.clk.add(24 * time.Hour)
	f.deliver(t)
	if len(f.sent) != 1 || f.sent[0].OldDate != "2030-01-01" || f.sent[0].NewDate != "2030-01-20" {
		t.Errorf("sent %+v, want one move from 1 Jan to 20 Jan", f.sent)
	}
}

func TestDateMovedBackBeforeAnyoneWasToldSaysNothing(t *testing.T) {
	f := newChangeFixture(t)
	f.apply(t, move("2030-01-01", "2030-01-15"))
	f.apply(t, move("2030-01-15", "2030-01-01"))
	f.deliver(t)
	if len(f.sent) != 0 || len(f.rows(t, 1, outbox.ChannelTelegram)) != 0 {
		t.Errorf("sent %+v", f.sent)
	}
}

// An alert that was given up on and then sent by Retry was told all the same:
// moving back is news, not an undone move.
func TestMoveBackAfterARetriedAlertIsAnnounced(t *testing.T) {
	f := newChangeFixture(t)
	f.apply(t, move("2030-01-01", "2030-01-08"))
	mustExec(t, f.db, `UPDATE notifications SET status = 'failed', next_attempt_at = NULL`)
	if err := f.q.EnqueueRetry(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	f.deliver(t)
	f.apply(t, move("2030-01-08", "2030-01-01"))
	f.deliver(t)
	if len(f.sent) != 2 || f.sent[1].OldDate != "2030-01-08" || f.sent[1].NewDate != "2030-01-01" {
		t.Errorf("sent %+v, want the move and the move back", f.sent)
	}
}

// Point 7: a cancelled alert is not a failure.
func TestCancelledAlertLeavesNoFailure(t *testing.T) {
	f := newChangeFixture(t)
	f.apply(t, gone(1))
	f.apply(t, event.Changed{EventID: 1, Kind: event.ChangeBack})
	f.deliver(t)
	if rows := f.rows(t, 1, outbox.ChannelTelegram); len(rows) != 0 {
		t.Errorf("rows = %+v, want none", rows)
	}
}

// Point 9.
func TestAlertOfARemovedEventIsWithdrawn(t *testing.T) {
	f := newChangeFixture(t)
	f.apply(t, gone(1))
	mustExec(t, f.db, `UPDATE events SET hidden = 1 WHERE id = 1`)
	f.deliver(t)
	if rows := f.rows(t, 1, outbox.ChannelTelegram); len(f.sent) != 0 || len(rows) != 0 {
		t.Errorf("sent %+v, rows %+v", f.sent, rows)
	}
}

func mustExec(t *testing.T, db *sql.DB, query string) {
	t.Helper()
	if _, err := db.Exec(query); err != nil {
		t.Fatal(err)
	}
}

// A row the last look can't withdraw stays for the next pass, not sent.
func TestAlertThatCannotBeWithdrawnIsNotSent(t *testing.T) {
	f := newChangeFixture(t)
	f.apply(t, gone(1))
	mustExec(t, f.db, `UPDATE events SET hidden = 1 WHERE id = 1`)
	mustExec(t, f.db, `CREATE TRIGGER refuse BEFORE DELETE ON notifications BEGIN SELECT RAISE(ABORT, 'disk full'); END`)
	f.deliver(t)
	if len(f.sent) != 0 {
		t.Errorf("sent %+v", f.sent)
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
