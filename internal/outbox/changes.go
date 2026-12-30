package outbox

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/jfms7s/ticket-live-event-scanner/internal/event"
)

// ApplyChange saves changes the scraper saw, in one transaction: for each the
// history row, the event's new date for a move, and the queued alert (none
// for a quiet change or a session listed again). It reports whether an alert
// was queued. A change that no longer applies (another run saved it first, or
// the event was hidden) does nothing, which is what keeps a retried or
// overlapping run from alerting twice.
//
// Queued alerts that a change makes untrue are withdrawn: their rows are
// deleted, so they are never sent and show nowhere as failed.
func (q *Queue) ApplyChange(ctx context.Context, changes ...event.Changed) (bool, error) {
	now := Format(q.now())
	return q.inTx(ctx, func(tx *sql.Tx) (queued bool, err error) {
		for _, c := range changes {
			added, err := apply(ctx, tx, c, now)
			if err != nil {
				return false, err
			}
			queued = queued || added
		}
		return queued, nil
	})
}

// apply saves one change on tx and reports whether it queued an alert.
func apply(ctx context.Context, tx *sql.Tx, c event.Changed, now string) (bool, error) {
	applies, err := stillApplies(ctx, tx, c)
	if err != nil || !applies {
		return false, err
	}
	// A new date is announced from the last one people were told.
	told, err := withdraw(ctx, tx, c.EventID, untrueAfter(c.Kind))
	if err != nil {
		return false, err
	}
	if c.Kind == event.ChangeDate {
		if _, err := tx.ExecContext(ctx, `UPDATE events SET event_date = ? WHERE id = ?`, c.NewDate, c.EventID); err != nil {
			return false, fmt.Errorf("move event %d: %w", c.EventID, err)
		}
		c.OldDate = cmp.Or(told, c.OldDate)
	}
	changeID, err := record(ctx, tx, c, now)
	if err != nil || !announced(c) {
		return false, err
	}
	// The change's row id makes the key unique: a date that moves, moves back
	// and moves again is three alerts.
	key := fmt.Sprintf("changed-%d-%s-%d", c.EventID, c.Kind, changeID)
	return enqueue(ctx, tx, c.EventID, ChannelTelegram, key, "change", now, sql.NullInt64{Int64: changeID, Valid: true})
}

// announced reports whether c gets an alert. A date moved back before anyone
// was told of the move is nothing to say.
func announced(c event.Changed) bool {
	moveUndone := c.Kind == event.ChangeDate && c.OldDate == c.NewDate
	return !c.Quiet && c.Kind != event.ChangeBack && !moveUndone
}

// untrueAfter is the kind of queued alert a change of the given kind makes
// untrue: a return ends "no longer listed", and both a newer move and a
// removal end an earlier move.
func untrueAfter(kind string) string {
	if kind == event.ChangeBack {
		return event.ChangeRemoved
	}
	return event.ChangeDate
}

// withdraw deletes the event's unsent alerts of one kind of change and returns
// the old date of the first of them, or "" if there was none. A change that a
// retry got through was told, whatever became of its first alert.
func withdraw(ctx context.Context, tx *sql.Tx, eventID int64, kind string) (string, error) {
	const unsent = `FROM notifications AS n JOIN event_changes AS c ON c.id = n.change_id
		WHERE n.event_id = ? AND c.kind = ? AND NOT EXISTS (
			SELECT 1 FROM notifications AS s WHERE s.change_id = c.id AND s.status = 'sent')`
	var told string
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(c.old_date, '') `+unsent+` ORDER BY c.id LIMIT 1`, eventID, kind).Scan(&told)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read the unsent alerts of event %d: %w", eventID, err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM notifications WHERE id IN (SELECT n.id `+unsent+`)`, eventID, kind); err != nil {
		return "", fmt.Errorf("withdraw the alerts of event %d: %w", eventID, err)
	}
	return told, nil
}

// record adds c to the history and returns its id.
func record(ctx context.Context, tx *sql.Tx, c event.Changed, now string) (int64, error) {
	res, err := tx.ExecContext(ctx, `
		INSERT INTO event_changes (event_id, kind, old_date, new_date, detected_at)
		VALUES (?, ?, NULLIF(?, ''), NULLIF(?, ''), ?)`, c.EventID, c.Kind, c.OldDate, c.NewDate, now)
	if err != nil {
		return 0, fmt.Errorf("record change of event %d: %w", c.EventID, err)
	}
	return res.LastInsertId()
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

// unsentChange is the change announced by the event's latest Telegram
// notification, when that has not been sent; otherwise it is not valid. An
// alert that stopped being true is no longer there.
func unsentChange(ctx context.Context, tx *sql.Tx, eventID int64) (sql.NullInt64, error) {
	var id sql.NullInt64
	var status string
	err := tx.QueryRowContext(ctx, `
		SELECT status, change_id FROM notifications WHERE event_id = ? AND channel = 'telegram'
		ORDER BY attempted_at DESC, id DESC LIMIT 1`, eventID).Scan(&status, &id)
	if errors.Is(err, sql.ErrNoRows) || status == "sent" {
		return sql.NullInt64{}, nil
	}
	return id, err
}
