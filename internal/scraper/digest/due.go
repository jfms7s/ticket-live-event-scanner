package digest

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"time"
)

// The digest's weekly slot: Sunday 19:00 Lisbon.
const (
	slotDay  = time.Sunday
	slotHour = 19
)

// catchUpDays is how long after its slot a missed digest is still sent: one
// day, to Monday 19:00 Lisbon. A later catch-up would land a few days
// before the next regular digest with nearly the same content.
const catchUpDays = 1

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

// dueState is what digestDue decides.
type dueState int

const (
	// notDue: the digest week's digest is sent (or claimed), or its slot has
	// not come.
	notDue dueState = iota
	// due: send the digest week's digest now.
	due
	// missed: the digest week's digest was not sent and its catch-up window
	// is over; it is skipped.
	missed
)

func (s dueState) String() string {
	return [...]string{"notDue", "due", "missed"}[s]
}

// digestDue says whether a digest is to be sent at now, given the latest
// week in the digests table ("" when it is empty).
//
// The digest week at now is the ISO week of the latest Sunday 19:00 Lisbon.
// Its digest is due unless a week at or after it is recorded, which also
// covers a manual --digest-once earlier in the week (it records the ISO
// week it ran in). A digest missed on Sunday (the pod was down or
// restarting) is caught up until Monday 19:00 Lisbon; after that it is
// missed, and the next is the following Sunday's.
//
// An install that has never sent a digest (a first deployment, or one that
// only ever had the Telegram channel disabled) sends no catch-up for a week
// that is already over: it is due only on the Sunday evening itself, from
// 19:00 to midnight, and has nothing to report as missed.
func digestDue(now time.Time, lastSentWeek string) dueState {
	slot := lastSlot(now)
	week := weekKey(slot)
	if lastSentWeek == "" {
		if weekKey(now) == week {
			return due
		}
		return notDue
	}
	if lastSentWeek >= week {
		return notDue
	}
	end := time.Date(slot.Year(), slot.Month(), slot.Day()+catchUpDays, slotHour, 0, 0, 0, lisbon)
	if now.Before(end) {
		return due
	}
	return missed
}

// SendIfDue sends the digest when digestDue says one is due at now, for the
// digest week (the latest Sunday 19:00's ISO week), built as of now. It is
// what the hourly tick and start-up call, with the process's one Handled: a
// Sunday missed while the process was down is caught up at the next start
// or tick until Monday 19:00, and a longer miss is logged once and skipped.
// The sending is sendWeek's: the week is claimed before the post, a refused
// post releases it (to be retried on a later call), and one with an unknown
// outcome keeps it and is not posted again.
//
// "Last sent" ignores rows for weeks after the ISO week of now (a wrong
// clock, a manual insert), with a warning once: such a row would otherwise
// sort highest and silence the digest for good.
func SendIfDue(ctx context.Context, h *Handled, db *sql.DB, runLog RunLog, send Sender, now time.Time) error {
	// The latest legitimate row is the ISO week of now: a --digest-once
	// records the week it runs in, which from Monday is ahead of the digest
	// week.
	current := weekKey(now)
	var last, latest sql.NullString
	if err := db.QueryRowContext(ctx,
		`SELECT MAX(CASE WHEN week <= ? THEN week END), MAX(week) FROM digests`, current).Scan(&last, &latest); err != nil {
		return fmt.Errorf("check digests: %w", err)
	}
	if latest.String > current && h.once("future "+latest.String) {
		log.Printf("WARN the digests table has a row for %s, after the current week %s (a wrong clock or a manual insert?); it is ignored", latest.String, current)
	}

	slot := lastSlot(now)
	switch digestDue(now, last.String) {
	case due:
		return sendWeek(ctx, h, db, runLog, send, now, slot)
	case missed:
		if week := weekKey(slot); h.once("missed " + week) {
			log.Printf("WARN the digest for %s was not sent by its catch-up deadline (Monday 19:00 Lisbon) and is skipped; the next goes out on Sunday", week)
		}
	}
	return nil
}
