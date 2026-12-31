package discovery

import (
	"context"
	"database/sql"
	"math/rand/v2"
	"net/http"
	"testing"
	"time"
)

// later moves the runs' clock on and scrapes.
func later(t *testing.T, site *hubSite, db *sql.DB, d time.Duration, hubs ...string) {
	t.Helper()
	site.now = site.now.Add(d)
	if len(hubs) == 0 {
		hubs = []string{hubSlug}
	}
	_ = scrape(t, site, db, hubs...) // some runs here fail on purpose
}

// wait is three runs over a day: enough to take a session as gone.
func wait(t *testing.T, site *hubSite, db *sql.DB, hubs ...string) {
	t.Helper()
	for _, d := range []time.Duration{time.Hour, 12 * time.Hour, 12 * time.Hour} {
		later(t, site, db, d, hubs...)
	}
}

func TestGoneNeedsADayAndThreeRuns(t *testing.T) {
	site, db := seeded(t, 101, 102)
	site.list(102)
	later(t, site, db, time.Hour)
	later(t, site, db, 30*time.Hour) // a day, but only two runs
	requireState(t, db, 0, 101)
	later(t, site, db, time.Hour)
	requireState(t, db, 1, 101, "removed_from_hub 2030-01-01 ")

	site, db = seeded(t, 101, 102)
	site.list(102)
	for range 20 { // many runs, under a day
		later(t, site, db, time.Hour)
	}
	requireState(t, db, 0, 101)
}

func TestSessionOfTodayIsNeverAnnouncedGone(t *testing.T) {
	site, db := seeded(t, 101, 102)
	exec(t, db, `UPDATE events SET event_date = '2029-06-02' WHERE id = 101`)
	site.list(102)
	wait(t, site, db)
	requireState(t, db, 0, 101)
}

// Point 1: the limit on removals remembers what it held back.
func TestMassRemovalStaysQuietForGood(t *testing.T) {
	ids := []int64{101, 102, 103, 104, 105, 106, 107}
	site, db := seeded(t, append(ids, 999)...)
	for _, id := range ids[:4] {
		exec(t, db, `UPDATE events SET event_date = '2029-06-10' WHERE id = ?`, id)
	}
	site.list(999)
	wait(t, site, db)
	later(t, site, db, 30*24*time.Hour) // only three are still to come
	wait(t, site, db)
	if n := alerts(t, db); n != 0 {
		t.Errorf("%d alerts, want none ever", n)
	}
}

// Point 2.
func TestOneBadPageAndFlappingSayNothing(t *testing.T) {
	site, db := seeded(t, 101, 102)
	for range 60 {
		site.list(102)
		later(t, site, db, time.Hour)
		site.list(101, 102)
		later(t, site, db, time.Hour)
	}
	requireState(t, db, 0, 101)
}

// Point 3.
func TestDisagreeingHubsWithFailuresNeverMoveTheDate(t *testing.T) {
	site, db := seeded(t, 101)
	site.more[otherHub] = []int64{101}
	site.pageDates[otherHub] = map[int64]string{101: "2030-01-15"}
	for range 4 {
		later(t, site, db, time.Hour, hubSlug, otherHub)
		site.list() // its own hub fails
		later(t, site, db, time.Hour, hubSlug, otherHub)
		site.list(101)
		site.more[otherHub] = nil
		later(t, site, db, time.Hour, hubSlug, otherHub)
		site.more[otherHub] = []int64{101}
	}
	requireState(t, db, 0, 101)
}

// Point 4.
func TestSessionMovedBetweenHubsIsNotGoneWhenItsNewHubIsPaused(t *testing.T) {
	site, db := seeded(t, 101, 102)
	site.more[otherHub] = []int64{101}
	site.list(102)
	later(t, site, db, time.Hour, hubSlug, otherHub)
	wait(t, site, db) // the new hub is paused
	requireState(t, db, 0, 101)
}

// A session that moved to another hub takes its date from there.
func TestMoveToAnotherHubAnnouncesItsDateOnce(t *testing.T) {
	site, db := seeded(t, 101, 102)
	site.more[otherHub] = []int64{101}
	site.pageDates[otherHub] = map[int64]string{101: "2030-01-15"}
	site.list(102)
	later(t, site, db, time.Hour, hubSlug, otherHub)
	requireState(t, db, 1, 101, "date_changed 2030-01-01 2030-01-15")

	// Flapping between the two hubs says nothing more.
	delivered(t, db)
	for range 5 {
		site.list(101, 102)
		site.more[otherHub] = []int64{900}
		later(t, site, db, time.Hour, hubSlug, otherHub)
		site.list(102)
		site.more[otherHub] = []int64{101}
		later(t, site, db, time.Hour, hubSlug, otherHub)
	}
	if n := alerts(t, db); n != 1 {
		t.Errorf("%d alerts, want 1", n)
	}
}

func TestFirstComparisonIsSavedWithoutAnAlert(t *testing.T) {
	site, db := newHubSite(t, 101), migratedDB(t)
	mustScrape(t, site, db)
	site.cardDates[101] = "2030-01-15"
	mustScrape(t, site, db)
	requireState(t, db, 0, 101, "date_changed 2030-01-01 2030-01-15")
	site.cardDates[101] = "2030-01-20"
	mustScrape(t, site, db)
	if n := alerts(t, db); n != 1 {
		t.Errorf("%d alerts after a later move, want 1", n)
	}
}

// An old row nobody has compared yet may have left its page long ago.
func TestSessionGoneBeforeTheUpgradeIsNeverAnnounced(t *testing.T) {
	site, db := seeded(t, 101, 102)
	exec(t, db, `UPDATE events SET date_compared = 0`) // as the migration leaves it
	site.list(102)
	wait(t, site, db)
	wait(t, site, db)
	requireState(t, db, 0, 101)

	site.list(101, 102)
	later(t, site, db, time.Hour)
	site.list(102)
	wait(t, site, db)
	requireState(t, db, 1, 101, "removed_from_hub 2030-01-01 ")
}

// The hub page itself was read, so its cards count, whatever happens to a new
// session's own page.
func TestBrokenDetailPageDoesNotSilenceItsHub(t *testing.T) {
	site, db := seeded(t, 101, 102)
	site.detail[103] = func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) }
	site.cardDates[102] = "2030-01-15"
	site.list(102, 103)
	wait(t, site, db)
	requireState(t, db, 2, 101, "removed_from_hub 2030-01-01 ")
	requireState(t, db, 2, 102, "date_changed 2030-01-01 2030-01-15")
}

// Point 8: a card without a readable id may be any session.
func TestCardWithoutAnIDStopsRemovals(t *testing.T) {
	site, db := seeded(t, 101, 102)
	site.list(0, 102)
	wait(t, site, db)
	requireState(t, db, 0, 101)
}

// Point 10: the run's time limit expires; what it did see is saved.
func TestChangesAreSavedWhenTheRunTimesOut(t *testing.T) {
	site, db := seeded(t, 101)
	site.cardDates[101] = "2030-01-15"
	s := hangingScraper(t, site, []string{"/evento/" + otherHub}, hubSlug, otherHub)
	s.db, s.queue, s.hubTimeout = db, newQueue(db), time.Minute
	s.now = func() time.Time { return site.now }
	if err := s.LoadKnownIDs(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := discoverReturns(t, s, ctx); err == nil {
		t.Error("the cut run succeeded")
	}
	requireState(t, db, 1, 101, "date_changed 2030-01-01 2030-01-15")
}

// Weeks of hourly runs over two hubs that fail, drop sessions, show each
// other's sessions with wrong dates and serve unreadable cards, with one real
// move and one real cancellation in the middle: exactly those two are said.
func TestLongNoisySequence(t *testing.T) {
	const moved, cancelled = 103, 104
	own := []int64{101, 102, moved, cancelled, 105, 106, 107, 108}
	site, db := newHubSite(t, own...), migratedDB(t)
	site.more[otherHub] = []int64{201}
	mustScrape(t, site, db, hubSlug, otherHub)
	later(t, site, db, time.Hour, hubSlug, otherHub)

	rng := rand.New(rand.NewPCG(1, 2))
	listed := own
	// 102 is on both hubs, which never agree on its date.
	site.pageDates[otherHub] = map[int64]string{102: "2030-03-03"}
	for hour := range 24 * 30 {
		switch hour {
		case 200:
			site.cardDates[moved] = "2030-02-02"
		case 400:
			listed = []int64{101, 102, moved, 105, 106, 107, 108}
		}
		page, other := noisyPage(rng, listed), []int64{201, 102}
		switch rng.IntN(10) {
		case 0:
			page = nil // the page fails
		case 1:
			other = nil
		case 2:
			page = append(page, 0) // an unreadable card
		}
		site.list(page...)
		site.more[otherHub] = other
		later(t, site, db, time.Hour, hubSlug, otherHub)
	}

	requireState(t, db, 2, moved, "date_changed 2030-01-01 2030-02-02")
	requireState(t, db, 2, cancelled, "removed_from_hub 2030-01-01 ")
}

// noisyPage is listed with each session now and then left out, and sometimes
// most of them.
func noisyPage(rng *rand.Rand, listed []int64) []int64 {
	if rng.IntN(20) == 0 {
		return listed[:1]
	}
	var page []int64
	for _, id := range listed {
		if rng.IntN(8) != 0 {
			page = append(page, id)
		}
	}
	return page
}
