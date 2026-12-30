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

// maxRemovalsPerHub is the most sessions one run may find gone from a hub
// and still announce: more is a site change, not that many cancellations.
const maxRemovalsPerHub = 5

// trackedEvent is a stored, visible event as it was before the run.
type trackedEvent struct {
	date string
	// hubSlug is the hub page that listed it; empty on old rows.
	hubSlug string
	// removed: already recorded as gone from its hub page.
	removed bool
}

// parsedCard is what a hub card says about a session.
type parsedCard struct {
	// day is empty when the card's date can't be used.
	day     string
	hubSlug string
}

func (s *Scraper) loadTracked(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, `SELECT id, COALESCE(event_date, ''), COALESCE(hub_slug, ''), `+
		outbox.RemovedSQL+` FROM events WHERE hidden = 0`)
	if err != nil {
		return fmt.Errorf("query tracked events: %w", err)
	}
	defer rows.Close()
	s.tracked = map[int64]trackedEvent{}
	for rows.Next() {
		var id int64
		var e trackedEvent
		if err := rows.Scan(&id, &e.date, &e.hubSlug, &e.removed); err != nil {
			return fmt.Errorf("scan tracked event: %w", err)
		}
		s.tracked[id] = e
	}
	return rows.Err()
}

// see notes the cards of a hub page that parsed.
func (s *Scraper) see(hubSlug string, cards []event.Discovered) {
	s.parsed[hubSlug] = true
	for _, c := range cards {
		day := dayOf(c.EventDate)
		if c.MultipleSessions {
			day = ""
		}
		s.seen[c.EventID] = append(s.seen[c.EventID], parsedCard{day: day, hubSlug: hubSlug})
	}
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

// applyChanges saves what this run's pages say changed. Each change is its
// own transaction: one that fails is found again by the next run.
func (s *Scraper) applyChanges(ctx context.Context, today string) error {
	changes := s.seenChanges(ctx, today)
	if s.allParsed() {
		changes = append(changes, s.removals(today)...)
	}
	var errs []error
	for _, c := range changes {
		queued, err := s.queue.ApplyChange(ctx, c)
		if err != nil {
			errs = append(errs, fmt.Errorf("save change of event %d: %w", c.EventID, err))
		} else if queued {
			log.Printf("Queued %s alert for event %d", c.Kind, c.EventID)
		}
	}
	return errors.Join(errs...)
}

// seenChanges are the changes of the known sessions some page listed: back
// after a removal, and moved to another day.
func (s *Scraper) seenChanges(ctx context.Context, today string) []event.Changed {
	var changes []event.Changed
	for _, id := range slices.Sorted(maps.Keys(s.seen)) {
		e, ok := s.tracked[id]
		if !ok {
			continue
		}
		s.learnHub(ctx, id, e)
		if e.removed {
			changes = append(changes, event.Changed{EventID: id, Kind: event.ChangeBack})
		}
		if day := movedTo(id, e.date, s.seen[id], today); day != "" {
			// Cards carry the day only: keep the time of day.
			changes = append(changes, event.Changed{EventID: id, Kind: event.ChangeDate,
				OldDate: e.date, NewDate: day + e.date[len(dateLayout):]})
		}
	}
	return changes
}

// learnHub records the hub of a row from before hubs were stored: only a
// session whose hub is known can be found gone from it.
func (s *Scraper) learnHub(ctx context.Context, id int64, e trackedEvent) {
	if e.hubSlug != "" {
		return
	}
	// Not fatal: it is tried again next run.
	if _, err := s.db.ExecContext(ctx, `UPDATE events SET hub_slug = ? WHERE id = ? AND hub_slug IS NULL`,
		s.seen[id][0].hubSlug, id); err != nil {
		log.Printf("WARN recording the hub of event %d: %v", id, err)
	}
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
		log.Printf("WARN event %d: hub pages show different dates %v; not changing it", id, days)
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

// allParsed reports whether every configured hub page parsed this run: only
// then does a session on none of them mean it is gone.
func (s *Scraper) allParsed() bool {
	return !slices.ContainsFunc(s.cfg.HubPages, func(hub string) bool { return !s.parsed[hub] })
}

// removals are the active sessions no page lists, at most maxRemovalsPerHub
// per hub (a hub with more gets none).
func (s *Scraper) removals(today string) []event.Changed {
	byHub := s.goneByHub(today)
	var changes []event.Changed
	for _, hubID := range slices.Sorted(maps.Keys(byHub)) {
		gone := byHub[hubID]
		if len(gone) > maxRemovalsPerHub {
			log.Printf("ERROR hub page %d: %d sessions are no longer listed; taken as a site change, none announced", hubID, len(gone))
			continue
		}
		changes = append(changes, gone...)
	}
	return changes
}

// goneByHub groups the sessions found gone by the ID of the hub that listed
// them. A session whose hub is unknown, or not scraped this run (paused,
// removed), is left out: its page was never looked at.
func (s *Scraper) goneByHub(today string) map[int64][]event.Changed {
	watched := map[int64]bool{}
	for _, hub := range s.cfg.HubPages {
		watched[parse.ExtractIDFromSlug(hub)] = true
	}
	gone := map[int64][]event.Changed{}
	for _, id := range slices.Sorted(maps.Keys(s.tracked)) {
		e := s.tracked[id]
		hubID := parse.ExtractIDFromSlug(e.hubSlug)
		// dayOf is "" for a missing or unreadable date, which sorts before today.
		if len(s.seen[id]) == 0 && !e.removed && watched[hubID] && dayOf(e.date) >= today {
			gone[hubID] = append(gone[hubID], event.Changed{EventID: id, Kind: event.ChangeRemoved, OldDate: e.date})
		}
	}
	return gone
}
