package repository

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"
)

func insertInviteTestEvent(t *testing.T, db *sql.DB, id int64) {
	t.Helper()
	if _, err := db.Exec(`
		INSERT INTO events (id, slug, title, url, discovered_at)
		VALUES (?, 'slug', 'Title', 'http://example.com', '2026-08-17T09:00:00Z')
	`, id); err != nil {
		t.Fatalf("insert event: %v", err)
	}
}

func readInvite(t *testing.T, db *sql.DB, id int64) (status, errMsg *string) {
	t.Helper()
	ev, err := GetEvent(context.Background(), db, id, time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("GetEvent: %v", err)
	}
	return ev.InviteStatus, ev.InviteError
}

func strOrNil(p *string) string {
	if p == nil {
		return "<nil>"
	}
	return *p
}

func TestNewEventHasNoInviteStatus(t *testing.T) {
	db := setupTestDB(t)
	insertInviteTestEvent(t, db, 1)

	status, errMsg := readInvite(t, db, 1)
	if status != nil || errMsg != nil {
		t.Fatalf("invite = (%s, %s), want (<nil>, <nil>)", strOrNil(status), strOrNil(errMsg))
	}
}

// purchase calls SetEventPurchased, failing the test on an error, and returns
// whether the flag changed.
func purchase(t *testing.T, db *sql.DB, id int64, purchased bool) bool {
	t.Helper()
	changed, err := SetEventPurchased(context.Background(), db, id, purchased)
	if err != nil {
		t.Fatalf("SetEventPurchased(%v): %v", purchased, err)
	}
	return changed
}

// wantInvite fails the test unless the event's invite state is (status, errMsg);
// "" means nil.
func wantInvite(t *testing.T, db *sql.DB, id int64, status, errMsg string) {
	t.Helper()
	gotStatus, gotErr := readInvite(t, db, id)
	nilIfEmpty := func(s string) string {
		if s == "" {
			return "<nil>"
		}
		return s
	}
	if strOrNil(gotStatus) != nilIfEmpty(status) || strOrNil(gotErr) != nilIfEmpty(errMsg) {
		t.Fatalf("invite = (%s, %s), want (%s, %s)", strOrNil(gotStatus), strOrNil(gotErr), nilIfEmpty(status), nilIfEmpty(errMsg))
	}
}

func TestSetEventPurchasedMarksInvitePending(t *testing.T) {
	db := setupTestDB(t)
	ctx := context.Background()
	insertInviteTestEvent(t, db, 1)

	purchase(t, db, 1, true)
	if status, _ := readInvite(t, db, 1); strOrNil(status) != "pending" {
		t.Fatalf("invite_status = %s, want pending", strOrNil(status))
	}

	// Recording the purchase again while it is already recorded changes
	// nothing: no new invite is published, so the invite state stays.
	if err := setInvite(ctx, db, 1, "failed", "smtp down"); err != nil {
		t.Fatalf("setInvite: %v", err)
	}
	if purchase(t, db, 1, true) {
		t.Errorf("SetEventPurchased(true) on a purchased event reported changed")
	}
	if status, _ := readInvite(t, db, 1); strOrNil(status) != "failed" {
		t.Fatalf("invite_status = %s, want failed (unchanged)", strOrNil(status))
	}

	// A failed invite is reset to pending (with its error cleared) by a
	// real re-purchase (untick, tick), since that publishes a new invite.
	purchase(t, db, 1, false)
	if !purchase(t, db, 1, true) {
		t.Fatalf("SetEventPurchased re-purchase reported no change, want changed")
	}
	wantInvite(t, db, 1, "pending", "")
}

func TestSetEventPurchasedReportsChange(t *testing.T) {
	db := setupTestDB(t)
	ctx := context.Background()
	insertInviteTestEvent(t, db, 1)

	for i, step := range []struct {
		purchased, want bool
	}{
		{false, false}, // already not purchased
		{true, true},
		{true, false},
		{false, true},
		{false, false},
	} {
		if changed := purchase(t, db, 1, step.purchased); changed != step.want {
			t.Errorf("step %d: SetEventPurchased(%v) changed = %v, want %v", i, step.purchased, changed, step.want)
		}
	}

	if _, err := SetEventPurchased(ctx, db, 404, true); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("SetEventPurchased(unknown) err = %v, want sql.ErrNoRows", err)
	}
}

func TestSetEventNotPurchasedKeepsInviteStatus(t *testing.T) {
	db := setupTestDB(t)
	ctx := context.Background()
	insertInviteTestEvent(t, db, 1)

	purchase(t, db, 1, true)
	if err := setInvite(ctx, db, 1, "sent", ""); err != nil {
		t.Fatalf("setInvite: %v", err)
	}
	purchase(t, db, 1, false)
	// The invite already went out; unticking doesn't unsend it.
	wantInvite(t, db, 1, "sent", "")
}

func TestListEventsIncludesInvite(t *testing.T) {
	db := setupTestDB(t)
	ctx := context.Background()
	insertInviteTestEvent(t, db, 1)
	if _, err := SetEventPurchased(ctx, db, 1, true); err != nil {
		t.Fatalf("SetEventPurchased: %v", err)
	}
	if err := setInvite(ctx, db, 1, "failed", "boom"); err != nil {
		t.Fatalf("setInvite: %v", err)
	}

	events, err := ListEvents(ctx, db, "", time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("got %d events, want 1", len(events))
	}
	if strOrNil(events[0].InviteStatus) != "failed" || strOrNil(events[0].InviteError) != "boom" {
		t.Fatalf("invite = (%s, %s), want (failed, boom)", strOrNil(events[0].InviteStatus), strOrNil(events[0].InviteError))
	}
}

// setInvite sets an event's invite state the way the delivery poller does.
func setInvite(ctx context.Context, db *sql.DB, id int64, status, errMsg string) error {
	var e any
	if errMsg != "" {
		e = errMsg
	}
	_, err := db.ExecContext(ctx, `UPDATE events SET invite_status = ?, invite_error = ? WHERE id = ?`, status, e, id)
	return err
}
