package outbox

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/jfms7s/ticket-live-event-scanner/internal/event"
)

// ApplyChange saves a change the scraper saw, in one transaction: the history
// row, the event's new date for a move, and the queued alert (none for a
// session listed again). It reports whether an alert was queued. A change
// that no longer applies (another run saved it first, or the event was
// hidden) does nothing, which is what keeps a retried or overlapping run
// from alerting twice.
func (q *Queue) ApplyChange(ctx context.Context, c event.Changed) (bool, error) {
	tx, err := q.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback()

	applies, err := stillApplies(ctx, tx, c)
	if err != nil || !applies {
		return false, err
	}
	now := Format(q.now())
	res, err := tx.ExecContext(ctx, `
		INSERT INTO event_changes (event_id, kind, old_date, new_date, detected_at)
		VALUES (?, ?, NULLIF(?, ''), NULLIF(?, ''), ?)`, c.EventID, c.Kind, c.OldDate, c.NewDate, now)
	if err != nil {
		return false, fmt.Errorf("record change of event %d: %w", c.EventID, err)
	}
	changeID, err := res.LastInsertId()
	if err != nil {
		return false, fmt.Errorf("change id: %w", err)
	}
	queued, err := act(ctx, tx, c, changeID, now)
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit: %w", err)
	}
	if queued {
		q.nudge()
	}
	return queued, nil
}

// stillApplies checks c against the rows as they are now, under the
// transaction's write lock.
func stillApplies(ctx context.Context, tx *sql.Tx, c event.Changed) (bool, error) {
	var date string
	var removed bool
	err := tx.QueryRowContext(ctx, `
		SELECT COALESCE(event_date, ''), `+RemovedSQL+` FROM events WHERE id = ? AND hidden = 0`, c.EventID).
		Scan(&date, &removed)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read event %d: %w", c.EventID, err)
	}
	switch c.Kind {
	case event.ChangeBack:
		return removed, nil
	case event.ChangeRemoved:
		return !removed && date == c.OldDate, nil
	}
	return date == c.OldDate, nil
}

// RemovedSQL is a column over events: whether the session is recorded as gone
// from its hub page.
const RemovedSQL = `COALESCE((SELECT kind FROM event_changes WHERE event_id = events.id
	AND kind IN ('removed_from_hub','back_on_hub') ORDER BY id DESC LIMIT 1), '') = 'removed_from_hub'`

// act does what the recorded change asks for and reports whether it queued an
// alert.
func act(ctx context.Context, tx *sql.Tx, c event.Changed, changeID int64, now string) (bool, error) {
	if c.Kind == event.ChangeBack {
		// An alert still waiting to say it is gone would now be false.
		_, err := tx.ExecContext(ctx, `
			UPDATE notifications SET status = 'failed', next_attempt_at = NULL, confirmed_at = ?,
			       error = 'not sent: the session is listed again'
			WHERE event_id = ? AND status = 'pending'
			  AND change_id IN (SELECT id FROM event_changes WHERE kind = 'removed_from_hub')`, now, c.EventID)
		return false, err
	}
	if c.Kind == event.ChangeDate {
		if _, err := tx.ExecContext(ctx, `UPDATE events SET event_date = ? WHERE id = ?`, c.NewDate, c.EventID); err != nil {
			return false, fmt.Errorf("move event %d: %w", c.EventID, err)
		}
	}
	// The change's row id makes the key unique: a date that moves, moves back
	// and moves again is three alerts.
	key := fmt.Sprintf("changed-%d-%s-%d", c.EventID, c.Kind, changeID)
	return enqueue(ctx, tx, c.EventID, ChannelTelegram, key, "change", now, sql.NullInt64{Int64: changeID, Valid: true})
}

// unsentChange is the change announced by the event's latest Telegram
// notification, when that has not been sent and no later change has made it
// untrue; otherwise it is not valid.
func unsentChange(ctx context.Context, tx *sql.Tx, eventID int64) (sql.NullInt64, error) {
	var id sql.NullInt64
	err := tx.QueryRowContext(ctx, `
		SELECT c.id
		FROM (SELECT status, change_id FROM notifications WHERE event_id = ? AND channel = 'telegram'
		      ORDER BY attempted_at DESC, id DESC LIMIT 1) AS latest
		JOIN event_changes c ON c.id = latest.change_id
		WHERE latest.status <> 'sent' AND NOT EXISTS (
			SELECT 1 FROM event_changes later
			WHERE later.event_id = c.event_id AND later.id > c.id
			  AND (later.kind = c.kind OR (c.kind = 'removed_from_hub' AND later.kind = 'back_on_hub')))`, eventID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return sql.NullInt64{}, nil
	}
	return id, err
}
