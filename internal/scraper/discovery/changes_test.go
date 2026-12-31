package discovery

import (
	"context"
	"database/sql"
	"slices"
	"testing"
	"time"

	"github.com/jfms7s/ticket-live-event-scanner/internal/scraper/config"
	"github.com/jfms7s/ticket-live-event-scanner/internal/webui/repository"
)

const otherHub = "jazz-hub-600"

// scrape is one run over the given hub pages.
func scrape(t *testing.T, site *hubSite, db *sql.DB, hubs ...string) error {
	t.Helper()
	cfg := config.Config{UserAgent: "test", HubPages: hubs}
	s := newScraper(cfg, site.srv.URL, db, newQueue(db))
	s.now = func() time.Time { return site.now }
	if err := s.LoadKnownIDs(context.Background()); err != nil {
		t.Fatal(err)
	}
	return s.Discover(context.Background())
}

func mustScrape(t *testing.T, site *hubSite, db *sql.DB, hubs ...string) {
	t.Helper()
	if len(hubs) == 0 {
		hubs = []string{hubSlug}
	}
	if err := scrape(t, site, db, hubs...); err != nil {
		t.Fatal(err)
	}
}

// seeded is a database that knows the given sessions of site's first hub,
// each dated 2030-01-01 and compared with its card once.
func seeded(t *testing.T, ids ...int64) (*hubSite, *sql.DB) {
	t.Helper()
	site, db := newHubSite(t, ids...), migratedDB(t)
	mustScrape(t, site, db)
	mustScrape(t, site, db)
	return site, db
}

func exec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}

// changes lists an event's recorded changes, oldest first, as
// "kind old new".
func changes(t *testing.T, db *sql.DB, id int64) []string {
	t.Helper()
	rows, err := db.Query(`SELECT kind || ' ' || COALESCE(old_date, '') || ' ' || COALESCE(new_date, '')
		FROM event_changes WHERE event_id = ? ORDER BY id`, id)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

// delivered marks every queued alert as sent.
func delivered(t *testing.T, db *sql.DB) {
	t.Helper()
	exec(t, db, `UPDATE notifications SET status = 'sent'`)
}

// alerts counts the change notifications queued.
func alerts(t *testing.T, db *sql.DB) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM notifications
		WHERE triggered_by = 'change' AND channel = 'telegram' AND change_id IS NOT NULL`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func storedDate(t *testing.T, db *sql.DB, id int64) string {
	t.Helper()
	var d string
	if err := db.QueryRow(`SELECT COALESCE(event_date, '') FROM events WHERE id = ?`, id).Scan(&d); err != nil {
		t.Fatal(err)
	}
	return d
}

func requireState(t *testing.T, db *sql.DB, wantAlerts int, id int64, want ...string) {
	t.Helper()
	if n := alerts(t, db); n != wantAlerts {
		t.Errorf("%d alerts queued, want %d", n, wantAlerts)
	}
	if got := changes(t, db, id); !slices.Equal(got, want) {
		t.Errorf("changes of %d = %q, want %q", id, got, want)
	}
}

func TestMovedDateIsSavedAndAlertedOnce(t *testing.T) {
	site, db := seeded(t, 101)
	exec(t, db, `UPDATE events SET event_date = '2030-01-01T21:00'`)
	site.cardDates[101] = "2030-01-15"

	mustScrape(t, site, db)
	mustScrape(t, site, db)

	requireState(t, db, 1, 101, "date_changed 2030-01-01T21:00 2030-01-15T21:00")
	if got := storedDate(t, db, 101); got != "2030-01-15T21:00" {
		t.Errorf("event_date = %q", got)
	}
}

func TestSameDayIsNoChange(t *testing.T) {
	site, db := seeded(t, 101)
	exec(t, db, `UPDATE events SET event_date = '2030-01-01T21:00'`)
	site.cardDates[101] = "2030-01-01T18:00"
	mustScrape(t, site, db)
	requireState(t, db, 0, 101)
}

func TestMoveAndMoveBackAndAgainAlertsEachTime(t *testing.T) {
	site, db := seeded(t, 101)
	for _, d := range []string{"2030-01-15", "2030-01-01", "2030-01-15"} {
		site.cardDates[101] = d
		mustScrape(t, site, db)
		delivered(t, db)
	}
	if n := alerts(t, db); n != 3 {
		t.Errorf("%d alerts, want 3", n)
	}
}

func TestMoveOnTwoHubPagesAlertsOnce(t *testing.T) {
	site, db := seeded(t, 101)
	site.more[otherHub] = []int64{101}
	site.cardDates[101] = "2030-01-15"
	mustScrape(t, site, db, hubSlug, otherHub)
	requireState(t, db, 1, 101, "date_changed 2030-01-01 2030-01-15")
}

// Nothing is said when the date can't be trusted.
func TestNoDateAlert(t *testing.T) {
	for name, tc := range map[string]struct {
		stored, card string
		multi        bool
	}{
		"stored missing":    {stored: "", card: "2030-01-15"},
		"stored unreadable": {stored: "soon", card: "2030-01-15"},
		"card unreadable":   {stored: "2030-01-01", card: "em breve"},
		"past session":      {stored: "2020-01-01", card: "2030-01-15"},
		"card in the past":  {stored: "2030-01-01", card: "2020-01-15"},
		"several sessions":  {stored: "2030-01-01", card: "2030-01-15", multi: true},
	} {
		t.Run(name, func(t *testing.T) {
			site, db := seeded(t, 101)
			exec(t, db, `UPDATE events SET event_date = ?`, tc.stored)
			site.cardDates[101], site.multi[101] = tc.card, tc.multi
			mustScrape(t, site, db)
			requireState(t, db, 0, 101)
			if got := storedDate(t, db, 101); got != tc.stored {
				t.Errorf("event_date = %q, want it kept", got)
			}
		})
	}
}

func TestHiddenEventNeverAlerts(t *testing.T) {
	site, db := seeded(t, 101, 102)
	if err := repository.HideEvent(context.Background(), db, 101); err != nil {
		t.Fatal(err)
	}
	site.cardDates[101] = "2030-01-15"
	mustScrape(t, site, db)
	site.list(102)
	wait(t, site, db)
	requireState(t, db, 0, 101)
}

func TestGoneSessionAlertsOnceAndAgainAfterReturning(t *testing.T) {
	site, db := seeded(t, 101, 102)
	site.list(102)
	wait(t, site, db)
	wait(t, site, db)
	requireState(t, db, 1, 101, "removed_from_hub 2030-01-01 ")

	// Back: recorded, the unsent alert is withdrawn, nothing new is sent.
	site.list(101, 102)
	mustScrape(t, site, db)
	mustScrape(t, site, db)
	requireState(t, db, 0, 101, "removed_from_hub 2030-01-01 ", "back_on_hub  ")

	// It takes a full new wait to be announced again.
	site.list(102)
	later(t, site, db, time.Hour)
	if n := alerts(t, db); n != 0 {
		t.Errorf("%d alerts one run after it vanished again", n)
	}
	wait(t, site, db)
	if n := alerts(t, db); n != 1 {
		t.Errorf("%d alerts after a second removal, want 1", n)
	}
}

func TestReturnWithANewDate(t *testing.T) {
	site, db := seeded(t, 101, 102)
	site.list(102)
	wait(t, site, db)
	site.list(101, 102)
	site.cardDates[101] = "2030-01-15"
	mustScrape(t, site, db)
	requireState(t, db, 1, 101, "removed_from_hub 2030-01-01 ", "back_on_hub  ", "date_changed 2030-01-01 2030-01-15")
}

// A false "no longer listed" goes to a shared channel: each of these says
// nothing.
func TestNoRemovalAlert(t *testing.T) {
	for name, tc := range map[string]struct {
		prepare func(site *hubSite, db *sql.DB)
		hubs    []string
	}{
		"past session": {prepare: func(_ *hubSite, db *sql.DB) {
			db.Exec(`UPDATE events SET event_date = '2020-01-01' WHERE id = 101`)
		}},
		"no date": {prepare: func(_ *hubSite, db *sql.DB) {
			db.Exec(`UPDATE events SET event_date = NULL WHERE id = 101`)
		}},
		"hub unknown": {prepare: func(_ *hubSite, db *sql.DB) {
			db.Exec(`UPDATE events SET hub_slug = NULL WHERE id = 101`)
		}},
		"its hub was paused or removed": {
			prepare: func(site *hubSite, _ *sql.DB) { site.more[otherHub] = []int64{900} },
			hubs:    []string{otherHub},
		},
		"an empty page": {prepare: func(site *hubSite, _ *sql.DB) { site.list() }},
		"another hub failed": {
			prepare: func(site *hubSite, _ *sql.DB) { site.more[otherHub] = nil },
			hubs:    []string{hubSlug, otherHub},
		},
		"another hub is misconfigured": {hubs: []string{hubSlug, "no-id"}},
		"listed on another hub": {
			prepare: func(site *hubSite, _ *sql.DB) { site.more[otherHub] = []int64{101} },
			hubs:    []string{hubSlug, otherHub},
		},
	} {
		t.Run(name, func(t *testing.T) {
			site, db := seeded(t, 101, 102)
			site.list(102)
			if tc.prepare != nil {
				tc.prepare(site, db)
			}
			if tc.hubs == nil {
				tc.hubs = []string{hubSlug}
			}
			wait(t, site, db, tc.hubs...)
			requireState(t, db, 0, 101)
		})
	}
}

// A row from before hubs were recorded learns its hub when a page lists it.
func TestListedSessionLearnsItsHub(t *testing.T) {
	site, db := seeded(t, 101, 102)
	exec(t, db, `UPDATE events SET hub_slug = NULL`)
	mustScrape(t, site, db)
	site.list(102)
	wait(t, site, db)
	requireState(t, db, 1, 101, "removed_from_hub 2030-01-01 ")
}

// Five gone from a hub are announced; six are a site change, and another hub's
// are not counted with them.
func TestMoreThanFiveRemovalsOnAHubSendNone(t *testing.T) {
	for left, want := range map[int]int{1: 1, 2: 6} {
		site, db := newHubSite(t, 101, 102, 103, 104, 105, 106, 107), migratedDB(t)
		site.more[otherHub] = []int64{201, 202}
		mustScrape(t, site, db, hubSlug, otherHub)
		mustScrape(t, site, db, hubSlug, otherHub)
		site.list([]int64{107, 106}[:left]...)
		site.more[otherHub] = []int64{202}
		wait(t, site, db, hubSlug, otherHub)
		if n := alerts(t, db); n != want {
			t.Errorf("%d left on the hub: %d alerts, want %d", left, n, want)
		}
		requireState(t, db, want, 101, "removed_from_hub 2030-01-01 ")
	}
}

// There is no limit on date moves.
func TestEveryMoveFoundInOneRunIsAlerted(t *testing.T) {
	ids := []int64{101, 102, 103, 104, 105, 106, 107}
	site, db := seeded(t, ids...)
	for _, id := range ids {
		site.cardDates[id] = "2030-02-02"
	}
	mustScrape(t, site, db)
	if n := alerts(t, db); n != len(ids) {
		t.Errorf("%d alerts, want %d", n, len(ids))
	}
}

// The change, the new date and the alert are saved together or not at all.
func TestFailedQueueingSavesNothing(t *testing.T) {
	site, db := seeded(t, 101)
	site.cardDates[101] = "2030-01-15"
	exec(t, db, `CREATE TRIGGER refuse BEFORE INSERT ON notifications BEGIN SELECT RAISE(ABORT, 'disk full'); END`)

	if err := scrape(t, site, db, hubSlug); err == nil {
		t.Fatal("run succeeded although the alert could not be queued")
	}
	requireState(t, db, 0, 101)
	if got := storedDate(t, db, 101); got != "2030-01-01" {
		t.Errorf("event_date = %q, want it unchanged", got)
	}

	exec(t, db, `DROP TRIGGER refuse`)
	mustScrape(t, site, db)
	requireState(t, db, 1, 101, "date_changed 2030-01-01 2030-01-15")
}

// --scrape-once beside the server: both load the old state, one applies.
func TestOverlappingRunsAlertOnce(t *testing.T) {
	for name, change := range map[string]func(*hubSite){
		"moved":   func(s *hubSite) { s.cardDates[101] = "2030-01-15" },
		"removed": func(s *hubSite) { s.list(102) },
	} {
		t.Run(name, func(t *testing.T) {
			site, db := seeded(t, 101, 102)
			change(site)
			// One run short of taking 101 as gone, if it is not listed.
			later(t, site, db, time.Minute)
			later(t, site, db, time.Minute)
			delivered(t, db)
			exec(t, db, `DELETE FROM notifications WHERE triggered_by = 'change'`)
			exec(t, db, `DELETE FROM event_changes`)
			exec(t, db, `UPDATE events SET event_date = '2030-01-01'`)
			site.now = site.now.Add(25 * time.Hour)
			runOverlapping(t, site, db)
			if n := alerts(t, db); n != 1 || len(changes(t, db, 101)) != 1 {
				t.Errorf("%d alerts, changes %q; want one of each", n, changes(t, db, 101))
			}
		})
	}
}

// runOverlapping has two scrapers load the same state, then both run.
func runOverlapping(t *testing.T, site *hubSite, db *sql.DB) {
	t.Helper()
	cfg := config.Config{UserAgent: "test", HubPages: []string{hubSlug}}
	a, b := newScraper(cfg, site.srv.URL, db, newQueue(db)), newScraper(cfg, site.srv.URL, db, newQueue(db))
	for _, s := range []*Scraper{a, b} {
		s.now = func() time.Time { return site.now }
		if err := s.LoadKnownIDs(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	for _, s := range []*Scraper{a, b} {
		if err := s.Discover(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
}

func TestHubPagesShowingDifferentDatesChangeNothing(t *testing.T) {
	if got := movedTo(1, "2030-01-01", []parsedCard{{day: "2030-01-15"}, {day: "2030-01-22"}}, "2026-12-30"); got != "" {
		t.Errorf("moved to %q", got)
	}
}

// Removed from the dashboard while the run was going.
func TestEventHiddenDuringTheRunNeverAlerts(t *testing.T) {
	site, db := seeded(t, 101)
	site.cardDates[101] = "2030-01-15"
	s, err := loadedScraper(t, site, db, newQueue(db))
	if err != nil {
		t.Fatal(err)
	}
	if err := repository.HideEvent(context.Background(), db, 101); err != nil {
		t.Fatal(err)
	}
	if err := s.Discover(context.Background()); err != nil {
		t.Fatal(err)
	}
	requireState(t, db, 0, 101)
}

// What a run can't record fails it, and so does an unreadable change history.
func TestChangeTrackingFailures(t *testing.T) {
	site, db := seeded(t, 101)
	exec(t, db, `UPDATE events SET hub_slug = NULL`)
	exec(t, db, `CREATE TRIGGER refuse BEFORE UPDATE ON events BEGIN SELECT RAISE(ABORT, 'disk full'); END`)
	if err := scrape(t, site, db, hubSlug); err == nil {
		t.Error("run succeeded without recording the hub")
	}
	exec(t, db, `DROP TRIGGER refuse`)
	exec(t, db, `UPDATE events SET missing_since = '2029-06-01T00:00:00Z'`)
	exec(t, db, `CREATE TRIGGER refuse BEFORE UPDATE ON events BEGIN SELECT RAISE(ABORT, 'disk full'); END`)
	if err := scrape(t, site, db, hubSlug); err == nil {
		t.Error("run succeeded without clearing the missing mark")
	}
	site.list(102)
	exec(t, db, `DROP TRIGGER refuse`)
	exec(t, db, `UPDATE events SET hub_slug = ?`, hubSlug)
	exec(t, db, `CREATE TRIGGER refuse BEFORE UPDATE ON events BEGIN SELECT RAISE(ABORT, 'disk full'); END`)
	if err := scrape(t, site, db, hubSlug); err == nil {
		t.Error("run succeeded without counting the missing session")
	}

	exec(t, db, `DROP TABLE notifications`)
	exec(t, db, `DROP TABLE event_changes`)
	if _, err := loadedScraper(t, site, db, newQueue(db)); err == nil {
		t.Error("loaded without the change history")
	}
}
