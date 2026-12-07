package digest

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// The digest's weekly slot: Sunday 19:00 Lisbon.
const (
	slotDay  = time.Sunday
	slotHour = 19
)

// lastSlot is the latest Sunday 19:00 Lisbon at or before now. The
// wall-clock time is kept across daylight saving changes.
func lastSlot(now time.Time) time.Time {
	lt := now.In(lisbon)
	back := (int(lt.Weekday()) - int(slotDay) + 7) % 7
	at := time.Date(lt.Year(), lt.Month(), lt.Day()-back, slotHour, 0, 0, 0, lisbon)
	if at.After(now) {
		at = time.Date(lt.Year(), lt.Month(), lt.Day()-back-7, slotHour, 0, 0, 0, lisbon)
	}
	return at
}

// digestDue reports whether a digest is to be sent at now, given the latest
// week in the digests table ("" when it is empty).
//
// The digest week at now is the ISO week of the latest Sunday 19:00
// Lisbon, so a digest missed on Sunday (the pod was down or restarting) is
// still due from Monday until the next Sunday 19:00, when that week's takes
// over: only the latest missed week is ever sent. It is due unless a week
// at or after it is recorded, which also covers a manual --digest-once
// earlier in the week (it records the ISO week it ran in).
//
// An install that has never sent a digest (a first deployment, or one that
// only ever had the Telegram channel disabled) sends no catch-up for a week
// that is already over: it is due only on the Sunday evening itself, from
// 19:00 to midnight.
func digestDue(now time.Time, lastSentWeek string) bool {
	slot := lastSlot(now)
	week := weekKey(slot)
	if lastSentWeek == "" {
		return weekKey(now) == week
	}
	return lastSentWeek < week
}

// SendIfDue sends the digest when digestDue says one is due at now, for the
// digest week (the latest Sunday 19:00's ISO week), built as of now. It is
// what the hourly tick and start-up call: a Sunday missed while the process
// was down is caught up at the next start or tick. Calls must not overlap
// (one goroutine runs them); the sending itself is Send's, so a failed post
// is returned and retried on a later call, and one with an unknown outcome
// is recorded and not posted again.
func SendIfDue(ctx context.Context, db *sql.DB, runLog RunLog, send Sender, now time.Time) error {
	var last sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT MAX(week) FROM digests`).Scan(&last); err != nil {
		return fmt.Errorf("check digests: %w", err)
	}
	if !digestDue(now, last.String) {
		return nil
	}
	return sendWeek(ctx, db, runLog, send, now, lastSlot(now))
}
