package digest

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/jfms7s/ticket-live-event-scanner/internal/notifier/telegram"
)

// Sender posts the digest text to the chat and returns the message id.
type Sender func(ctx context.Context, text string) (string, error)

// claimTimeout bounds one write of a week's claim (taking or releasing
// it). The write has its own context: the run's may be cancelled (a
// shutdown) or expired, and the claim must still be kept or released.
const claimTimeout = 10 * time.Second

// Handled is what one process remembers between digest checks: the weeks
// it posted, may have posted, or found claimed by another, so it never
// posts a week twice whatever the digests table says afterwards (a row
// deleted by hand, a restored backup), and the one-off log lines already
// written. The zero value is ready to use; it is safe for concurrent use.
type Handled struct {
	mu     sync.Mutex
	weeks  map[string]bool
	logged map[string]bool
}

func (h *Handled) has(week string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.weeks[week]
}

func (h *Handled) set(week string, on bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.weeks == nil {
		h.weeks = map[string]bool{}
	}
	if on {
		h.weeks[week] = true
	} else {
		delete(h.weeks, week)
	}
}

// once reports whether key is new, and remembers it: a log line written
// under it is written once per process.
func (h *Handled) once(key string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.logged[key] {
		return false
	}
	if h.logged == nil {
		h.logged = map[string]bool{}
	}
	h.logged[key] = true
	return true
}

// Send builds this week's digest and posts it once, for `--digest-once`.
// The week is claimed in the digests table first (see sendWeek), so a
// second call the same week, here or in the server, posts nothing.
func Send(ctx context.Context, h *Handled, db *sql.DB, runLog RunLog, send Sender, now time.Time) error {
	return sendWeek(ctx, h, db, runLog, send, now, now)
}

// sendWeek posts the digest for the ISO week that holds week, built as of
// now, unless that week is already claimed. A duplicate post to the shared
// channel is the costly failure and a missed digest the cheap one, so it
// fails closed:
//
//   - The week's row is written (claimed) BEFORE the post. The primary key
//     lets one claimant win: a second process, or a second call, finds the
//     row and posts nothing. If the row cannot be written, nothing is posted.
//   - The claim is released (the row deleted) only when the post is known
//     not to have gone out: Telegram refused it. The next call, or the
//     caller's retry, then claims the week again and posts it.
//   - A post whose outcome is unknown (telegram.ErrDeliveryUnknown, or the
//     context cancelled or expired while it was in flight) keeps the claim
//     and is not retried: the message may be in the channel.
//   - If a release fails, the week stays claimed and its digest is skipped,
//     with an ERROR in the log.
//
// The claim's sent_at is when it was taken, just before the post.
func sendWeek(ctx context.Context, h *Handled, db *sql.DB, runLog RunLog, send Sender, now, week time.Time) error {
	key := weekKey(week)
	if h.has(key) {
		return nil
	}
	d, err := build(ctx, db, runLog, now, week)
	if err != nil {
		return fmt.Errorf("build digest: %w", err)
	}
	text := Format(d)
	if n := utf8.RuneCountInString(text); n > MaxMessageLen {
		return fmt.Errorf("digest is %d characters, over Telegram's %d", n, MaxMessageLen)
	}
	// Shutting down: do not claim a week this call would not get to post.
	if err := ctx.Err(); err != nil {
		return err
	}

	claimed, err := claim(ctx, db, d.Week, now)
	if err != nil {
		return fmt.Errorf("claim the digest for %s (not sent): %w", d.Week, err)
	}
	if !claimed {
		h.set(d.Week, true)
		log.Printf("Digest for %s was already sent (or is being sent); not sent again", d.Week)
		return nil
	}
	h.set(d.Week, true)

	id, err := send(ctx, text)
	switch {
	case err == nil:
		log.Printf("Sent the digest for %s (message_id: %s; %d upcoming, %d new)", d.Week, id, d.UpcomingTotal, d.NewCount)
		return nil
	case outcomeUnknown(ctx, err):
		log.Printf("Digest %s may or may not have been sent (%v); kept as sent, not retried", d.Week, err)
		return nil
	}
	if rerr := release(ctx, db, d.Week); rerr != nil {
		log.Printf("ERROR the digest for %s was not sent (%v) and its claim could not be released (%v): this week's digest is skipped", d.Week, err, rerr)
		return fmt.Errorf("send digest: %w", err)
	}
	h.set(d.Week, false)
	return fmt.Errorf("send digest: %w", err)
}

// outcomeUnknown reports whether a failed post may still have reached the
// channel: the client said so, or the context ended while it was in flight
// (whatever the error, the request may have been on the wire).
func outcomeUnknown(ctx context.Context, err error) bool {
	return errors.Is(err, telegram.ErrDeliveryUnknown) ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		ctx.Err() != nil
}

// claim writes week's row, reporting false if it already exists.
func claim(ctx context.Context, db *sql.DB, week string, now time.Time) (bool, error) {
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), claimTimeout)
	defer cancel()
	res, err := db.ExecContext(wctx, `INSERT INTO digests (week, sent_at) VALUES (?, ?) ON CONFLICT (week) DO NOTHING`,
		week, now.UTC().Format("2006-01-02T15:04:05Z"))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

// release deletes week's row, taken by claim, after a post that did not go
// out.
func release(ctx context.Context, db *sql.DB, week string) error {
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), claimTimeout)
	defer cancel()
	_, err := db.ExecContext(wctx, `DELETE FROM digests WHERE week = ?`, week)
	return err
}
