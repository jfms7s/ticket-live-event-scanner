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

const (
	// A session is taken as gone once it has been missing from every
	// complete run for goneAfter, and from at least goneRuns of them.
	goneAfter = 24 * time.Hour
	goneRuns  = 3
	// maxRemovalsPerHub is the most sessions missing from one hub that are
	// still announced: more is a site change, not that many cancellations.
	maxRemovalsPerHub = 5
)

// applyMissing counts a complete run against the sessions it didn't find, and
// records the ones now taken as gone.
func (s *Scraper) applyMissing(ctx context.Context, today string) error {
	byHub, err := s.countMissing(ctx, today)
	errs := []error{err}
	for _, hubID := range slices.Sorted(maps.Keys(byHub)) {
		errs = append(errs, s.applyGone(ctx, hubID, byHub[hubID], today))
	}
	return errors.Join(errs...)
}

// countMissing adds this run to every upcoming session of a watched hub that
// no page listed, and returns all missing sessions, counted now or earlier, by
// their hub. A session whose hub is unknown or not watched (paused, removed)
// is not counted: its page was never looked at. Nor is one whose date was
// never compared with a card: it may have left long before the first run that
// looks for changes.
func (s *Scraper) countMissing(ctx context.Context, today string) (map[int64][]int64, error) {
	watched := map[int64]bool{}
	for _, hub := range s.cfg.HubPages {
		watched[parse.ExtractIDFromSlug(hub)] = true
	}
	byHub := map[int64][]int64{}
	var errs []error
	for _, id := range slices.Sorted(maps.Keys(s.tracked)) {
		e := s.tracked[id]
		hubID := parse.ExtractIDFromSlug(e.hubSlug)
		if len(s.view.seen[id]) > 0 || e.removed || !e.compared || !watched[hubID] {
			continue
		}
		// dayOf is "" for a missing or unreadable date, which sorts before
		// today.
		if dayOf(e.date) >= today {
			errs = append(errs, s.countRun(ctx, id, &e))
			s.tracked[id] = e
		}
		if !e.missingSince.IsZero() {
			byHub[hubID] = append(byHub[hubID], id)
		}
	}
	return byHub, errors.Join(errs...)
}

// countRun notes one more complete run without the session.
func (s *Scraper) countRun(ctx context.Context, id int64, e *trackedEvent) error {
	if e.missingSince.IsZero() {
		e.missingSince = s.now()
	}
	e.missingRuns++
	_, err := s.db.ExecContext(ctx, `UPDATE events SET missing_since = ?, missing_runs = ? WHERE id = ?`,
		outbox.Format(e.missingSince), e.missingRuns, id)
	if err != nil {
		return fmt.Errorf("count event %d as missing: %w", id, err)
	}
	return nil
}

// due are the missing sessions to announce now: missing long enough, and
// dated tomorrow or later.
func (s *Scraper) due(missing []int64, today string) []int64 {
	var due []int64
	for _, id := range missing {
		e := s.tracked[id]
		if e.missingRuns >= goneRuns && s.now().Sub(e.missingSince) >= goneAfter && dayOf(e.date) > today {
			due = append(due, id)
		}
	}
	return due
}

// goneTogether are the missing sessions that were still to come when the
// oldest of the due ones went missing.
func (s *Scraper) goneTogether(missing, due []int64) []int64 {
	since := s.tracked[due[0]].missingSince
	for _, id := range due {
		if t := s.tracked[id].missingSince; t.Before(since) {
			since = t
		}
	}
	day := since.In(lisbon).Format(dateLayout)
	var out []int64
	for _, id := range missing {
		if dayOf(s.tracked[id].date) >= day {
			out = append(out, id)
		}
	}
	return out
}

// applyGone records the due sessions of one hub as gone, each with its alert.
// With more than maxRemovalsPerHub missing, all of them are recorded at once
// and none is announced, so they stay quiet for as long as they are missing.
func (s *Scraper) applyGone(ctx context.Context, hubID int64, missing []int64, today string) error {
	due := s.due(missing, today)
	if len(due) == 0 {
		return nil
	}
	together := s.goneTogether(missing, due)
	if len(together) > maxRemovalsPerHub {
		log.Printf("ERROR hub page %d: %d sessions are no longer listed; taken as a site change, none will be announced", hubID, len(together))
		return s.apply(ctx, s.removals(together, true)...)
	}
	var errs []error
	for _, c := range s.removals(due, false) {
		errs = append(errs, s.apply(ctx, c))
	}
	return errors.Join(errs...)
}

func (s *Scraper) removals(ids []int64, quiet bool) []event.Changed {
	changes := make([]event.Changed, len(ids))
	for i, id := range ids {
		changes[i] = event.Changed{EventID: id, Kind: event.ChangeRemoved, Quiet: quiet, OldDate: s.tracked[id].date}
	}
	return changes
}
