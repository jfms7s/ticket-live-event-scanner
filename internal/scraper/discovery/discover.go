package discovery

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"
	// The image (alpine) has no zone database.
	_ "time/tzdata"

	"github.com/jfms7s/ticket-live-event-scanner/internal/event"
	"github.com/jfms7s/ticket-live-event-scanner/internal/scraper/parse"
)

// Discover fetches every tracked hub page and publishes any new sessions
// found on them, then saves what changed on the known ones. It never crawls
// site-wide listings.
func (s *Scraper) Discover(ctx context.Context) error {
	today := s.now().In(lisbon).Format(dateLayout)
	s.view = runView{seen: map[int64][]parsedCard{}, ok: map[string]bool{}}
	err := s.scrapeHubs(ctx, today)
	// The changes of the pages that did parse are saved even when another
	// hub failed.
	return errors.Join(err, s.applyChanges(ctx, today))
}

// scrapeHubs scrapes each configured hub page in turn.
func (s *Scraper) scrapeHubs(ctx context.Context, today string) error {
	var errorCount int

	for i, hubSlug := range s.cfg.HubPages {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		hubID := parse.ExtractIDFromSlug(hubSlug)
		if hubID == 0 {
			// A misconfigured entry: it can never be scraped, so say so
			// on every run instead of skipping it silently.
			err := fmt.Errorf("hub page %q has no event ID in its slug", hubSlug)
			log.Printf("ERROR %v", err)
			s.Stats.Hubs = append(s.Stats.Hubs, HubStats{Slug: hubSlug, Err: err})
			errorCount++
			continue
		}

		time.Sleep(time.Duration(s.cfg.RequestDelayMS) * time.Millisecond)

		hub := HubStats{Slug: hubSlug, ID: hubID}
		published := s.Stats.EventsPublished
		hub.Err = s.scrapeHub(ctx, hubSlug, hubID, today, len(s.cfg.HubPages)-i, &hub)
		hub.NewEvents = s.Stats.EventsPublished - published
		s.Stats.Hubs = append(s.Stats.Hubs, hub)
		if hub.Err != nil {
			log.Printf("Error fetching hub page %s: %v", hubSlug, hub.Err)
			errorCount++
		} else {
			s.view.ok[hubSlug] = true
		}
	}

	if errorCount > 0 {
		s.Stats.Errors = errorCount
		return fmt.Errorf("discovery completed with %d error(s)", errorCount)
	}

	return nil
}

// scrapeHub runs fetchHubPage under the hub's own budget (hubBudget, worked
// out now from what is left of the run and hubsLeft, this hub included), so a
// slow or hanging hub is abandoned and the run goes on to the next one. A hub
// cut that way fails with an error that says so; one stopped because the run
// itself ended does not.
func (s *Scraper) scrapeHub(ctx context.Context, hubSlug string, hubID int64, today string, hubsLeft int, hub *HubStats) error {
	deadline, hasDeadline := ctx.Deadline()
	budget := hubBudget(time.Until(deadline), hasDeadline, hubsLeft, s.hubTimeout, s.hubFloor)
	hctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	err := s.fetchHubPage(hctx, hubSlug, hubID, today, hub)
	if err != nil && ctx.Err() == nil && errors.Is(hctx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("hub page %d timed out after %v: %w", hubID, budget, hctx.Err())
	}
	return err
}

// hubBudget is how long a hub may take: an equal share of the run's
// remaining time among the hubsLeft hubs still to scrape, at most limit and
// at least floor (limit wins if floor is above it). Without a run deadline
// it is limit. Because it is worked out as each hub starts, time a fast hub
// does not use goes to the hubs after it. The share is truncated to the
// millisecond so the timed-out error reads cleanly.
func hubBudget(remaining time.Duration, hasDeadline bool, hubsLeft int, limit, floor time.Duration) time.Duration {
	if !hasDeadline {
		return limit
	}
	share := (remaining / time.Duration(max(hubsLeft, 1))).Truncate(time.Millisecond)
	return min(max(share, floor), limit)
}

// fetchHubPage fetches a venue/series hub page and discovers new session
// links on it with parse.ParseHubSessions, which ignores the similar-events
// widget.
//
// It fills hub's session counts; today is the current date in
// Europe/Lisbon (YYYY-MM-DD).
func (s *Scraper) fetchHubPage(ctx context.Context, hubSlug string, hubID int64, today string, hub *HubStats) error {
	hubURL := fmt.Sprintf("%s/evento/%s", s.baseURL, hubSlug)
	body, err := s.fetcher.Fetch(ctx, hubURL, s.baseURL)
	if err != nil {
		return fmt.Errorf("fetch hub page %d: %w", hubID, err)
	}

	sessions, unreadable, err := parse.ParseHubSessions(body)
	if err != nil {
		return fmt.Errorf("parse hub page %d: %w", hubID, err)
	}
	// A tracked hub page always lists its sessions; zero cards most likely
	// means ticketline.pt changed its markup, which must not look like "no
	// new sessions".
	if len(sessions) == 0 {
		return fmt.Errorf("hub page %d: no session cards found (markup change?)", hubID)
	}

	if unreadable > 0 {
		log.Printf("WARN hub page %d: %d card(s) without a readable ID; no session counts as missing this run", hubID, unreadable)
	}
	s.view.see(hubSlug, sessions, unreadable)
	hub.SessionsSeen = len(sessions)
	for _, sess := range sessions {
		if isFutureSession(sess.EventDate, today) {
			hub.FutureSessions++
		}
	}

	errorCount, err := s.processSessions(ctx, sessions, hubSlug, hubID)
	if err != nil {
		return err
	}
	if errorCount > 0 {
		return fmt.Errorf("hub page %d: %d error(s) fetching events", hubID, errorCount)
	}

	return nil
}

// processSessions fetches and publishes each session of a hub page that is
// not already known or skipped, returning how many failed. It stops with an
// error once ctx is done.
func (s *Scraper) processSessions(ctx context.Context, sessions []event.Discovered, hubSlug string, hubID int64) (int, error) {
	var errorCount int
	for _, sess := range sessions {
		s.Stats.EventsFound++

		if s.knownIDs[sess.EventID] {
			continue
		}
		if s.skipIDs[sess.EventID] {
			// Rejected by this run or a recent one; retried once its
			// skipped-bucket key expires.
			s.Stats.Skipped++
			continue
		}

		// Once the hub's time is up, stop: the sessions left would each
		// still wait out the request delay only to fail.
		if err := sleep(ctx, time.Duration(s.cfg.RequestDelayMS)*time.Millisecond); err != nil {
			return errorCount, fmt.Errorf("hub page %d: %w", hubID, err)
		}

		if err := s.fetchAndPublishEvent(ctx, sess, hubSlug); errors.Is(err, errSkip) {
			s.skip(ctx, sess.EventID, err)
		} else if err != nil {
			log.Printf("Error fetching detail for hub session event %d: %v", sess.EventID, err)
			errorCount++
		}
	}
	return errorCount, nil
}

// sleep waits d, or returns ctx's error as soon as it is done (at once if it
// already is).
func sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// lisbon is the venue's time zone: "today" for future sessions is a
// Lisbon day.
var lisbon = mustLoadLocation("Europe/Lisbon")

func mustLoadLocation(name string) *time.Location {
	loc, err := time.LoadLocation(name)
	if err != nil {
		// The binary embeds the zone database (time/tzdata), so this only
		// fails on a typo.
		panic(err)
	}
	return loc
}

const dateLayout = "2006-01-02"

// isFutureSession reports whether a card's start date (date-only, or a
// date and time such as 2026-09-04T18:30) falls on today or later. today
// is YYYY-MM-DD; both are compared as dates, so the time of day of a
// session today doesn't matter. A date that doesn't parse is not future.
func isFutureSession(startDate, today string) bool {
	if len(startDate) < len(dateLayout) {
		return false
	}
	day := startDate[:len(dateLayout)]
	if _, err := time.Parse(dateLayout, day); err != nil {
		return false
	}
	return day >= today
}
