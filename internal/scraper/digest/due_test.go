package digest

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"
)

// String names a dueState in test failure messages.
func (s dueState) String() string {
	return [...]string{"notDue", "due", "missed"}[s]
}

// lis is a Lisbon wall-clock time, "2026-11-08 19:00:00".
func lis(t *testing.T, s string) time.Time {
	t.Helper()
	at, err := time.ParseInLocation("2006-01-02 15:04:05", s, lisbon)
	if err != nil {
		t.Fatal(err)
	}
	return at
}

func TestDigestDue(t *testing.T) {
	// 2026-W45 is Mon 2 to Sun 8 Nov 2026; its digest is due from Sunday
	// 8 Nov 19:00 Lisbon until Monday 9 Nov 19:00 (the catch-up window);
	// after that a miss is skipped, and 2026-W46's is due on Sunday 15 Nov.
	tests := []struct {
		name string
		now  string // Lisbon wall clock
		utc  string // or UTC, to pin the offset across a DST change
		last string
		want dueState
	}{
		// An ordinary week.
		{name: "Saturday before, last week sent", now: "2026-11-07 12:00:00", last: "2026-W44", want: notDue},
		{name: "Sunday 18:59:59", now: "2026-11-08 18:59:59", last: "2026-W44", want: notDue},
		{name: "Sunday 19:00", now: "2026-11-08 19:00:00", last: "2026-W44", want: due},
		{name: "Sunday 19:00, already sent", now: "2026-11-08 19:00:00", last: "2026-W45", want: notDue},
		{name: "Sunday 23:59:59, missed", now: "2026-11-08 23:59:59", last: "2026-W44", want: due},
		{name: "Monday 00:00 after a missed Sunday (ISO week rolled over)", now: "2026-11-09 00:00:00", last: "2026-W44", want: due},
		{name: "Monday 18:59:59, the end of the catch-up window", now: "2026-11-09 18:59:59", last: "2026-W44", want: due},
		{name: "Monday 19:00, past the catch-up window", now: "2026-11-09 19:00:00", last: "2026-W44", want: missed},
		{name: "Monday after a sent Sunday", now: "2026-11-09 10:00:00", last: "2026-W45", want: notDue},
		{name: "Monday 19:00 after a sent Sunday", now: "2026-11-09 19:00:00", last: "2026-W45", want: notDue},
		{name: "Saturday after a missed Sunday", now: "2026-11-14 12:00:00", last: "2026-W44", want: missed},
		{name: "next Sunday 18:59:59, the missed week is still skipped", now: "2026-11-15 18:59:59", last: "2026-W44", want: missed},
		{name: "next Sunday 19:00 after a sent Sunday", now: "2026-11-15 19:00:00", last: "2026-W45", want: due},
		{name: "next Sunday 19:00 after a skipped Sunday", now: "2026-11-15 19:00:00", last: "2026-W44", want: due},
		{name: "weeks of no digest: only the latest is due", now: "2026-11-09 09:00:00", last: "2026-W30", want: due},
		{name: "weeks of no digest, past the window", now: "2026-11-10 09:00:00", last: "2026-W30", want: missed},

		// A manual --digest-once takes the slot of the ISO week it ran in.
		{name: "manual digest on Monday morning: no catch-up for last week", now: "2026-11-09 09:00:00", last: "2026-W46", want: notDue},
		{name: "manual digest on Wednesday: nothing missed", now: "2026-11-11 15:00:00", last: "2026-W46", want: notDue},
		{name: "manual digest on Wednesday: Sunday not sent again", now: "2026-11-15 19:00:00", last: "2026-W46", want: notDue},

		// DST starts on Sun 29 Mar 2026 (01:00 UTC): 19:00 Lisbon is 18:00 UTC.
		{name: "March DST: Saturday before", now: "2026-03-28 19:00:00", last: "2026-W12", want: notDue},
		{name: "March DST: Sunday 18:59:59 Lisbon", utc: "2026-03-29 17:59:59", last: "2026-W12", want: notDue},
		{name: "March DST: Sunday 19:00 Lisbon", utc: "2026-03-29 18:00:00", last: "2026-W12", want: due},
		{name: "March DST: Monday after a missed Sunday", now: "2026-03-30 08:00:00", last: "2026-W12", want: due},
		{name: "March DST: Monday 18:59:59 Lisbon", utc: "2026-03-30 17:59:59", last: "2026-W12", want: due},
		{name: "March DST: Monday 19:00 Lisbon", utc: "2026-03-30 18:00:00", last: "2026-W12", want: missed},
		{name: "March DST: Monday after a sent Sunday", now: "2026-03-30 08:00:00", last: "2026-W13", want: notDue},
		// The Sunday before the change (22 Mar, winter time): Monday 19:00
		// Lisbon is 19:00 UTC.
		{name: "week before March DST: Monday 18:59:59 Lisbon", utc: "2026-03-23 18:59:59", last: "2026-W11", want: due},
		{name: "week before March DST: Monday 19:00 Lisbon", utc: "2026-03-23 19:00:00", last: "2026-W11", want: missed},

		// DST ends on Sun 25 Oct 2026 (01:00 UTC): 19:00 Lisbon is 19:00 UTC.
		{name: "October DST: Saturday before (summer time)", utc: "2026-10-24 18:00:00", last: "2026-W42", want: notDue},
		{name: "October DST: Sunday 18:59:59 Lisbon", utc: "2026-10-25 18:59:59", last: "2026-W42", want: notDue},
		{name: "October DST: Sunday 19:00 Lisbon", utc: "2026-10-25 19:00:00", last: "2026-W42", want: due},
		{name: "October DST: Monday after a missed Sunday", now: "2026-10-26 08:00:00", last: "2026-W42", want: due},
		{name: "October DST: Monday 18:59:59 Lisbon", utc: "2026-10-26 18:59:59", last: "2026-W42", want: due},
		{name: "October DST: Monday 19:00 Lisbon", utc: "2026-10-26 19:00:00", last: "2026-W42", want: missed},
		{name: "October DST: Monday after a sent Sunday", now: "2026-10-26 08:00:00", last: "2026-W43", want: notDue},
		// The Sunday before the change (18 Oct, summer time): Monday 19:00
		// Lisbon is 18:00 UTC.
		{name: "week before October DST: Monday 18:59:59 Lisbon", utc: "2026-10-19 17:59:59", last: "2026-W41", want: due},
		{name: "week before October DST: Monday 19:00 Lisbon", utc: "2026-10-19 18:00:00", last: "2026-W41", want: missed},

		// 2026 has 53 ISO weeks; W53 ends on Sun 3 Jan 2027.
		{name: "year end: Sunday 3 Jan is 2026-W53", now: "2027-01-03 19:00:00", last: "2026-W52", want: due},
		{name: "year end: Monday after a sent W53", now: "2027-01-04 09:00:00", last: "2026-W53", want: notDue},
		{name: "year end: Monday after a missed W53", now: "2027-01-04 09:00:00", last: "2026-W52", want: due},
		{name: "year end: Monday 19:00 after a missed W53", now: "2027-01-04 19:00:00", last: "2026-W52", want: missed},
		{name: "year end: 2027-W01 follows 2026-W53", now: "2027-01-10 19:00:00", last: "2026-W53", want: due},

		// No digest ever sent (a first deployment): only the scheduled
		// evening itself, never a catch-up for a week that is over, and
		// nothing to report as missed.
		{name: "first deployment: Sunday 18:59:59", now: "2026-11-08 18:59:59", last: "", want: notDue},
		{name: "first deployment: Sunday 19:00", now: "2026-11-08 19:00:00", last: "", want: due},
		{name: "first deployment: Sunday 23:59:59", now: "2026-11-08 23:59:59", last: "", want: due},
		{name: "first deployment: Monday 00:00", now: "2026-11-09 00:00:00", last: "", want: notDue},
		{name: "first deployment: Wednesday", now: "2026-11-11 12:00:00", last: "", want: notDue},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var now time.Time
			if tt.utc != "" {
				var err error
				if now, err = time.ParseInLocation("2006-01-02 15:04:05", tt.utc, time.UTC); err != nil {
					t.Fatal(err)
				}
			} else {
				now = lis(t, tt.now)
			}
			if got := digestDue(now, tt.last); got != tt.want {
				t.Errorf("digestDue(%s, %q) = %s, want %s", now.In(lisbon).Format("Mon 2006-01-02 15:04:05 MST"), tt.last, got, tt.want)
			}
		})
	}
}

// markSent records week's digest as sent, as an earlier Send did.
func markSent(t *testing.T, db *sql.DB, week string) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO digests (week, sent_at) VALUES (?, '2026-01-01T00:00:00Z')`, week); err != nil {
		t.Fatal(err)
	}
}

// sentWeeks lists the digests table's weeks in order.
func sentWeeks(t *testing.T, db *sql.DB) string {
	t.Helper()
	rows, err := db.Query(`SELECT week FROM digests ORDER BY week`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var w string
		if err := rows.Scan(&w); err != nil {
			t.Fatal(err)
		}
		out = append(out, w)
	}
	return strings.Join(out, ",")
}

// A pod that was down on Sunday evening posts the missed digest when it
// starts on Monday, once; a second start does not post it again, and the
// next Sunday's goes out as usual.
func TestSendIfDueCatchesUpAMissedSunday(t *testing.T) {
	db := testDB(t)
	markSent(t, db, "2026-W44")
	snd := &recordingSender{}
	h := &Handled{}

	if err := SendIfDue(context.Background(), h, db, fakeLog{}, snd.send, lis(t, "2026-11-09 08:00:00")); err != nil {
		t.Fatal(err)
	}
	if len(snd.texts) != 1 || !strings.Contains(snd.texts[0], "week of 2 – 8 Nov") {
		t.Fatalf("posted %q, want one digest for the week of 2 – 8 Nov", snd.texts)
	}
	if got := sentWeeks(t, db); got != "2026-W44,2026-W45" {
		t.Errorf("digests = %s, want the missed week 2026-W45 recorded (not the new ISO week)", got)
	}

	// A second start, and the hourly ticks of the rest of the week.
	for _, at := range []string{"2026-11-09 08:05:00", "2026-11-09 09:00:00", "2026-11-15 18:00:00"} {
		if err := SendIfDue(context.Background(), h, db, fakeLog{}, snd.send, lis(t, at)); err != nil {
			t.Fatal(err)
		}
	}
	if len(snd.texts) != 1 {
		t.Fatalf("posted %d digests, want 1", len(snd.texts))
	}

	if err := SendIfDue(context.Background(), h, db, fakeLog{}, snd.send, lis(t, "2026-11-15 19:00:00")); err != nil {
		t.Fatal(err)
	}
	if len(snd.texts) != 2 || !strings.Contains(snd.texts[1], "week of 9 – 15 Nov") {
		t.Errorf("posted %q, want the next Sunday's digest as the second", snd.texts)
	}
}

// Sunday's 19:00 tick and a restart in the same hour post one digest.
func TestSendIfDueSundayTickAndRestartSendOnce(t *testing.T) {
	db := testDB(t)
	markSent(t, db, "2026-W44")
	snd := &recordingSender{}
	h := &Handled{}
	for _, at := range []string{"2026-11-08 19:00:00", "2026-11-08 19:00:30", "2026-11-08 19:42:00", "2026-11-08 20:00:00"} {
		if err := SendIfDue(context.Background(), h, db, fakeLog{}, snd.send, lis(t, at)); err != nil {
			t.Fatal(err)
		}
	}
	if len(snd.texts) != 1 {
		t.Errorf("posted %d digests, want 1", len(snd.texts))
	}
}

// A failed post is retried on a later tick and then posted once.
func TestSendIfDueRetriesAFailedSendOnALaterTick(t *testing.T) {
	db := testDB(t)
	markSent(t, db, "2026-W44")
	snd := &recordingSender{err: errors.New("telegram down")}
	h := &Handled{}
	if err := SendIfDue(context.Background(), h, db, fakeLog{}, snd.send, lis(t, "2026-11-08 19:00:00")); err == nil {
		t.Fatal("SendIfDue hid a failed post")
	}
	if got := sentWeeks(t, db); got != "2026-W44" {
		t.Fatalf("digests = %s after a failed post, want nothing new recorded", got)
	}

	snd.err = nil
	for _, at := range []string{"2026-11-08 20:00:00", "2026-11-08 21:00:00"} {
		if err := SendIfDue(context.Background(), h, db, fakeLog{}, snd.send, lis(t, at)); err != nil {
			t.Fatal(err)
		}
	}
	if len(snd.texts) != 1 {
		t.Errorf("posted %d digests, want 1 (the retry)", len(snd.texts))
	}
}

// An install that never sent a digest does not post one for a week that is
// already over; its first is the next Sunday evening's.
func TestSendIfDueFirstDeploymentWaitsForSunday(t *testing.T) {
	db := testDB(t)
	snd := &recordingSender{}
	h := &Handled{}
	for _, at := range []string{"2026-11-11 12:00:00", "2026-11-15 18:00:00"} {
		if err := SendIfDue(context.Background(), h, db, fakeLog{}, snd.send, lis(t, at)); err != nil {
			t.Fatal(err)
		}
	}
	if len(snd.texts) != 0 {
		t.Fatalf("posted %d digests before Sunday 19:00 on an empty table, want 0", len(snd.texts))
	}
	if err := SendIfDue(context.Background(), h, db, fakeLog{}, snd.send, lis(t, "2026-11-15 19:00:00")); err != nil {
		t.Fatal(err)
	}
	if len(snd.texts) != 1 || sentWeeks(t, db) != "2026-W46" {
		t.Errorf("posted %d, digests = %s; want one digest for 2026-W46", len(snd.texts), sentWeeks(t, db))
	}
}
