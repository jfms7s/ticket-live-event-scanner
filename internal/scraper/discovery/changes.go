package discovery

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"slices"
	"time"

	"github.com/jfms7s/ticket-live-event-scanner/internal/event"
	"github.com/jfms7s/ticket-live-event-scanner/internal/outbox"
	"github.com/jfms7s/ticket-live-event-scanner/internal/scraper/parse"
)

// A false or repeated alert on the shared channel costs more than a missed or
// late one: every doubt here says nothing.

// saveTimeout bounds saving what a run saw. It has its own context: the run's
// may already have expired.
const saveTimeout = 30 * time.Second

// trackedEvent is a stored, visible event as it was before the run.
type trackedEvent struct {
	date string
	// hubSlug is the session's own hub page, which decides its date; empty
	// on old rows.
	hubSlug string
	// removed: already recorded as gone.
	removed bool
	// compared: this session's date has been compared with a card before.
	compared bool
	// disagreed: hub pages have shown it with different dates, or it has
	// changed hubs.
	disagreed bool
	// missingSince is the first complete run that didn't find it (zero: not
	// missing), and missingRuns how many such runs there have been.
	missingSince time.Time
	missingRuns  int
}

// parsedCard is what a hub card says about a session.
type parsedCard struct {
	// day is empty when the card's date can't be used.
	day     string
	hubSlug string
}

// runView is what one run's hub pages showed.
type runView struct {
	// seen is the cards by event, from every page that had any.
	seen map[int64][]parsedCard
	// ok is the hub pages that were scraped without error.
	ok map[string]bool
	// unreadable: some card had no readable ID, so it may be any session.
	unreadable bool
}

func (s *Scraper) loadTracked(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, `SELECT id, COALESCE(event_date, ''), COALESCE(hub_slug, ''), `+
		outbox.RemovedSQL+`, date_compared, hub_disagreed, COALESCE(missing_since, ''), missing_runs
		FROM events WHERE hidden = 0`)
	if err != nil {
		return fmt.Errorf("query tracked events: %w", err)
	}
	defer rows.Close()
	s.tracked = map[int64]trackedEvent{}
	for rows.Next() {
		var id int64
		var e trackedEvent
		var since string
		if err := rows.Scan(&id, &e.date, &e.hubSlug, &e.removed, &e.compared, &e.disagreed, &since, &e.missingRuns); err != nil {
			return fmt.Errorf("scan tracked event: %w", err)
		}
		// An empty or unreadable time is zero: not missing.
		e.missingSince, _ = time.Parse(time.RFC3339, since)
		s.tracked[id] = e
	}
	return rows.Err()
}

// see notes the cards of a hub page that parsed.
func (v *runView) see(hubSlug string, cards []event.Discovered, unreadable int) {
	v.unreadable = v.unreadable || unreadable > 0
	for _, c := range cards {
		day := dayOf(c.EventDate)
		if c.MultipleSessions {
			day = ""
		}
		v.seen[c.EventID] = append(v.seen[c.EventID], parsedCard{day: day, hubSlug: hubSlug})
	}
}

// complete reports whether every configured hub page was scraped and every
// card could be read: only then does a session on none of them count as
// missing.
func (s *Scraper) complete() bool {
	return !s.view.unreadable &&
		!slices.ContainsFunc(s.cfg.HubPages, func(hub string) bool { return !s.view.ok[hub] })
}

// dayOf is the YYYY-MM-DD day of a date or date and time, or "" if it has
// none.
func dayOf(date string) string {
	if len(date) < len(dateLayout) {
		return ""
	}
	day := date[:len(dateLayout)]
	if _, err := time.Parse(dateLayout, day); err != nil {
		return ""
	}
	return day
}

// applyChanges saves what this run's pages say changed, even when the run has
// run out of time. A change that fails is found again by the next run.
func (s *Scraper) applyChanges(ctx context.Context, today string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), saveTimeout)
	defer cancel()
	var errs []error
	for _, id := range slices.Sorted(maps.Keys(s.view.seen)) {
		if e, ok := s.tracked[id]; ok {
			errs = append(errs, s.applySeen(ctx, id, e, today))
		}
	}
	if s.complete() {
		errs = append(errs, s.applyMissing(ctx, today))
	}
	return errors.Join(errs...)
}

// apply saves changes together and logs the alert they queued.
func (s *Scraper) apply(ctx context.Context, changes ...event.Changed) error {
	queued, err := s.queue.ApplyChange(ctx, changes...)
	if err != nil {
		return fmt.Errorf("save change of event %d: %w", changes[0].EventID, err)
	}
	if queued {
		log.Printf("Queued %s alert for event %d", changes[0].Kind, changes[0].EventID)
	}
	return nil
}

// applySeen handles a known session some page listed: it is no longer
// missing, is back if it was recorded as gone, and may have moved.
func (s *Scraper) applySeen(ctx context.Context, id int64, e trackedEvent, today string) error {
	if !e.missingSince.IsZero() {
		if _, err := s.db.ExecContext(ctx, `UPDATE events SET missing_since = NULL, missing_runs = 0 WHERE id = ?`, id); err != nil {
			return fmt.Errorf("mark event %d as listed: %w", id, err)
		}
	}
	if e.removed {
		if err := s.apply(ctx, event.Changed{EventID: id, Kind: event.ChangeBack}); err != nil {
			return err
		}
	}
	return s.compareDate(ctx, id, e, today)
}

// usable are the session's cards from the hub pages that did not fail.
func (v *runView) usable(id int64) []parsedCard {
	var out []parsedCard
	for _, c := range v.seen[id] {
		if v.ok[c.hubSlug] {
			out = append(out, c)
		}
	}
	return out
}

// dateSource is where a session's date is to be read this run.
type dateSource struct {
	// cards are the cards of hub, the session's own hub from now on.
	cards []parsedCard
	hub   string
	// quiet: a different date is saved without an alert.
	quiet, disagreed bool
}

// source picks the cards that decide the session's date: those of its own
// hub, never another's while that one may still list it. Once a complete run
// shows it has left its hub, the hub that lists it instead takes over.
func (s *Scraper) source(id int64, e trackedEvent) (dateSource, bool) {
	usable := s.view.usable(id)
	src := dateSource{quiet: !e.compared, disagreed: e.disagreed || len(cardDays(usable)) > 1}
	if own := cardsOfHub(usable, e.hubSlug); len(own) > 0 {
		src.cards, src.hub = own, e.hubSlug
		return src, true
	}
	// An old row learns its hub from pages that agree; a known one is left
	// only on a complete run.
	if len(usable) == 0 || len(cardDays(usable)) > 1 || (e.hubSlug != "" && !s.complete()) {
		return src, false
	}
	src.cards, src.hub = usable, usable[0].hubSlug
	if e.hubSlug != "" {
		// Changing hubs again is not announced: two pages taking turns
		// would move the date back and forth.
		src.quiet, src.disagreed = src.quiet || e.disagreed, true
	}
	return src, true
}

func cardsOfHub(cards []parsedCard, hubSlug string) []parsedCard {
	id := parse.ExtractIDFromSlug(hubSlug)
	var out []parsedCard
	for _, c := range cards {
		if id != 0 && parse.ExtractIDFromSlug(c.hubSlug) == id {
			out = append(out, c)
		}
	}
	return out
}

// compareDate saves a move of the session's date, then what was learned about
// its hub, so that a failed save is tried the same way again.
func (s *Scraper) compareDate(ctx context.Context, id int64, e trackedEvent, today string) error {
	src, ok := s.source(id, e)
	if !ok {
		return s.remember(ctx, id, e.hubSlug, false, src.disagreed)
	}
	if day := movedTo(id, e.date, src.cards, today); day != "" {
		// Cards carry the day only: keep the time of day.
		err := s.apply(ctx, event.Changed{EventID: id, Kind: event.ChangeDate, Quiet: src.quiet,
			OldDate: e.date, NewDate: day + e.date[len(dateLayout):]})
		if err != nil {
			return err
		}
	}
	compared := dayOf(e.date) != "" && len(cardDays(src.cards)) == 1
	return s.remember(ctx, id, src.hub, compared, src.disagreed)
}

// remember records the session's hub and what has been seen of its date.
func (s *Scraper) remember(ctx context.Context, id int64, hubSlug string, compared, disagreed bool) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE events SET hub_slug = NULLIF(?, ''), date_compared = date_compared OR ?, hub_disagreed = hub_disagreed OR ?
		WHERE id = ?`, hubSlug, compared, disagreed, id)
	if err != nil {
		return fmt.Errorf("record the hub of event %d: %w", id, err)
	}
	return nil
}

// movedTo is the day the cards move an active session to, or "" for no move.
// Any card still showing the stored day means no move, and so do cards that
// disagree. A day already past is not a new date for a session.
func movedTo(id int64, stored string, cards []parsedCard, today string) string {
	old := dayOf(stored)
	days := cardDays(cards)
	if old < today || len(days) == 0 || slices.Contains(days, old) {
		return ""
	}
	if len(days) > 1 {
		log.Printf("WARN event %d: its hub page shows different dates %v; not changing it", id, days)
		return ""
	}
	if days[0] < today {
		return ""
	}
	return days[0]
}

// cardDays are the distinct usable days of the cards, sorted.
func cardDays(cards []parsedCard) []string {
	var days []string
	for _, c := range cards {
		if c.day != "" {
			days = append(days, c.day)
		}
	}
	slices.Sort(days)
	return slices.Compact(days)
}
