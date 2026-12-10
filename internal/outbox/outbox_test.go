package outbox

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jfms7s/ticket-live-event-scanner/internal/event"
	"github.com/jfms7s/ticket-live-event-scanner/internal/store"
)

func newQueue(t *testing.T) *Queue {
	t.Helper()
	db, err := store.Open(context.Background(), store.Options{Path: filepath.Join(t.TempDir(), "x.db"), AllowEmpty: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return &Queue{DB: db}
}

func hubOf(t *testing.T, db *sql.DB, id int64) sql.NullString {
	t.Helper()
	var h sql.NullString
	if err := db.QueryRow(`SELECT hub_slug FROM events WHERE id = ?`, id).Scan(&h); err != nil {
		t.Fatal(err)
	}
	return h
}

func disc(id int64, hub string) *event.Discovered {
	return &event.Discovered{EventID: id, Slug: "s", Title: "T", URL: "https://x", Reason: event.ReasonDiscovered, HubSlug: hub}
}

func TestHubSlugIsStoredKeptWhenAbsentAndMovedWhenGiven(t *testing.T) {
	q := newQueue(t)
	ctx := context.Background()
	if _, err := q.EnqueueDiscovered(ctx, disc(7, "hub-500")); err != nil {
		t.Fatal(err)
	}
	if h := hubOf(t, q.DB, 7); h.String != "hub-500" {
		t.Fatalf("hub_slug = %v, want hub-500", h)
	}
	if _, err := q.EnqueueDiscovered(ctx, disc(7, "")); err != nil {
		t.Fatal(err)
	}
	if h := hubOf(t, q.DB, 7); h.String != "hub-500" {
		t.Errorf("hub_slug after a message without a hub = %v, want hub-500", h)
	}
	if _, err := q.EnqueueDiscovered(ctx, disc(7, "hub-600")); err != nil {
		t.Fatal(err)
	}
	if h := hubOf(t, q.DB, 7); h.String != "hub-600" {
		t.Errorf("hub_slug after rediscovery on another hub = %v, want hub-600", h)
	}
}

func TestEventWithoutAHubHasNullHubSlug(t *testing.T) {
	q := newQueue(t)
	if _, err := q.EnqueueDiscovered(context.Background(), disc(8, "")); err != nil {
		t.Fatal(err)
	}
	if h := hubOf(t, q.DB, 8); h.Valid {
		t.Errorf("hub_slug = %v, want NULL", h)
	}
}

func TestRediscoveringTwiceQueuesOnce(t *testing.T) {
	q := newQueue(t)
	ctx := context.Background()
	first, err := q.EnqueueDiscovered(ctx, disc(9, ""))
	second, err2 := q.EnqueueDiscovered(ctx, disc(9, ""))
	if err != nil || err2 != nil || !first || second {
		t.Fatalf("queued = %v, %v (errors %v, %v), want true, false", first, second, err, err2)
	}
}

func countRows(t *testing.T, q *Queue, channel string) int {
	t.Helper()
	var n int
	if err := q.DB.QueryRow(`SELECT COUNT(*) FROM notifications WHERE channel = ?`, channel).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestBackoffAfterClampsToTheSchedule(t *testing.T) {
	tests := []struct {
		attempts int
		want     time.Duration
	}{
		{-3, time.Minute}, {0, time.Minute}, {1, time.Minute}, {2, 5 * time.Minute},
		{5, 12 * time.Hour}, {6, 12 * time.Hour}, {99, 12 * time.Hour},
	}
	for _, tt := range tests {
		if got := BackoffAfter(tt.attempts); got != tt.want {
			t.Errorf("BackoffAfter(%d) = %v, want %v", tt.attempts, got, tt.want)
		}
	}
}

func TestNowUsesTheInjectedClockOrTheRealOne(t *testing.T) {
	fixed := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	if got := (&Queue{Now: func() time.Time { return fixed }}).now(); !got.Equal(fixed) {
		t.Errorf("now() = %v, want %v", got, fixed)
	}
	if got := (&Queue{}).now(); time.Since(got) > time.Minute {
		t.Errorf("now() = %v, want about the current time", got)
	}
}

func TestWakeCallsNudgeWhenSet(t *testing.T) {
	(&Queue{}).Wake() // no Nudge: a no-op, not a panic
	calls := 0
	(&Queue{Nudge: func() { calls++ }}).Wake()
	if calls != 1 {
		t.Errorf("nudge called %d times, want 1", calls)
	}
}

func TestEnqueueDiscoveredNudgesOnlyWhenARowWasQueued(t *testing.T) {
	q := newQueue(t)
	calls := 0
	q.Nudge = func() { calls++ }
	ctx := context.Background()
	q.EnqueueDiscovered(ctx, disc(4, ""))
	q.EnqueueDiscovered(ctx, disc(4, ""))
	if calls != 1 {
		t.Errorf("nudge called %d times, want 1 (the second enqueue queued nothing)", calls)
	}
}

func TestEnqueueRetryQueuesAnotherTelegramRowAndNudges(t *testing.T) {
	q := newQueue(t)
	calls := 0
	q.Nudge = func() { calls++ }
	ctx := context.Background()
	q.EnqueueDiscovered(ctx, disc(5, ""))
	if err := q.EnqueueRetry(ctx, 5); err != nil {
		t.Fatalf("EnqueueRetry() error = %v", err)
	}
	if n := countRows(t, q, ChannelTelegram); n != 2 {
		t.Errorf("telegram rows = %d, want the original and the retry", n)
	}
	if calls != 2 {
		t.Errorf("nudge called %d times, want 2", calls)
	}
}

func TestEnqueueRetryRejectsUnknownAndHiddenEvents(t *testing.T) {
	q := newQueue(t)
	ctx := context.Background()
	q.EnqueueDiscovered(ctx, disc(6, ""))
	if _, err := q.DB.Exec(`UPDATE events SET hidden = 1 WHERE id = 6`); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{6, 404} {
		if err := q.EnqueueRetry(ctx, id); !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("EnqueueRetry(%d) error = %v, want sql.ErrNoRows", id, err)
		}
	}
	if n := countRows(t, q, ChannelTelegram); n != 1 {
		t.Errorf("telegram rows = %d, want only the original", n)
	}
}

func TestEnqueueInviteQueuesAnEmailRow(t *testing.T) {
	q := newQueue(t)
	ctx := context.Background()
	q.EnqueueDiscovered(ctx, disc(7, ""))
	if err := EnqueueInvite(ctx, q.DB, 7, time.Now()); err != nil {
		t.Fatalf("EnqueueInvite() error = %v", err)
	}
	if n := countRows(t, q, ChannelEmail); n != 1 {
		t.Errorf("email rows = %d, want 1", n)
	}
}

func TestEnqueueFailsOnAClosedDatabase(t *testing.T) {
	q := newQueue(t)
	q.DB.Close()
	ctx := context.Background()
	if _, err := q.EnqueueDiscovered(ctx, disc(8, "")); err == nil {
		t.Error("EnqueueDiscovered() on a closed DB returned nil")
	}
	if err := q.EnqueueRetry(ctx, 8); err == nil {
		t.Error("EnqueueRetry() on a closed DB returned nil")
	}
	if err := EnqueueInvite(ctx, q.DB, 8, time.Now()); err == nil || !strings.Contains(err.Error(), "queue email notification for event 8") {
		t.Errorf("EnqueueInvite() error = %v, want a wrapped queue error", err)
	}
}

func TestEnqueueDiscoveredFailsOnACancelledContext(t *testing.T) {
	q := newQueue(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := q.EnqueueDiscovered(ctx, disc(10, "")); err == nil {
		t.Error("EnqueueDiscovered() with a cancelled ctx returned nil")
	}
}
