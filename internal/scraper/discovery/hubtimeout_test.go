package discovery

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jfms7s/ticket-live-event-scanner/internal/scraper/config"
)

// hang answers nothing until the client gives up or the test ends.
func hang(release <-chan struct{}) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}
}

// hangingRun runs discovery over hubs against site, with the paths in slow
// hanging, and a hub sub-timeout of 50ms. It returns the scraper, how long the run
// took and its error.
func hangingRun(t *testing.T, site *hubSite, slow []string, hubs ...string) (*Scraper, time.Duration, error) {
	t.Helper()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, p := range slow {
			if r.URL.Path == p {
				hang(release)(w, r)
				return
			}
		}
		site.serve(w, r)
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) }) // runs before srv.Close

	db := migratedDB(t)
	s := newScraper(config.Config{UserAgent: "test", HubPages: hubs}, srv.URL, db, newQueue(db))
	s.hubTimeout = 50 * time.Millisecond
	if err := s.LoadKnownIDs(context.Background()); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	err := s.Discover(context.Background())
	return s, time.Since(start), err
}

// One hub whose page never answers is cut at its sub-timeout, counted as a
// failed hub, and the next hub is still scraped.
func TestDiscoverCutsAHangingHubAndScrapesTheNext(t *testing.T) {
	const slowHub = "slow-hub-7"
	site := newHubSite(t, 101)

	s, took, err := hangingRun(t, site, []string{"/evento/" + slowHub}, slowHub, hubSlug)

	if took > 5*time.Second {
		t.Errorf("the run took %v: the hanging hub was not cut at its 50ms sub-timeout", took)
	}
	if err == nil {
		t.Error("Discover = nil with a hub that timed out, want an error")
	}
	if s.Stats.Errors != 1 {
		t.Errorf("Stats.Errors = %d, want 1 (the timed-out hub)", s.Stats.Errors)
	}
	if len(s.Stats.Hubs) != 2 {
		t.Fatalf("Hubs = %+v, want both hubs", s.Stats.Hubs)
	}
	slow, next := s.Stats.Hubs[0], s.Stats.Hubs[1]
	if slow.Slug != slowHub || !errors.Is(slow.Err, context.DeadlineExceeded) || !strings.Contains(slow.Err.Error(), "timed out") {
		t.Errorf("slow hub = %+v, want a timed-out error", slow)
	}
	if next.Slug != hubSlug || next.Err != nil || next.SessionsSeen != 1 || next.NewEvents != 1 {
		t.Errorf("next hub = %+v, want it scraped with its one session", next)
	}
}

// A hub cut while fetching its sessions' detail pages stops there: it does
// not go on to wait out the request delay for every session left.
func TestDiscoverStopsAHubsSessionsAtItsSubTimeout(t *testing.T) {
	site := newHubSite(t, 101, 102, 103)

	s, took, err := hangingRun(t, site, []string{"/evento/session-101"}, hubSlug)

	if took > 5*time.Second {
		t.Errorf("the run took %v: the hub was not cut at its 50ms sub-timeout", took)
	}
	if err == nil || len(s.Stats.Hubs) != 1 || !errors.Is(s.Stats.Hubs[0].Err, context.DeadlineExceeded) {
		t.Fatalf("Discover = %v, hubs %+v; want the hub timed out", err, s.Stats.Hubs)
	}
	site.mu.Lock()
	defer site.mu.Unlock()
	if site.detailFetches[102] != 0 || site.detailFetches[103] != 0 {
		t.Errorf("detail fetches after the cut = %v, want none", site.detailFetches)
	}
}
