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

// hangingScraper builds a scraper over hubs against site, with the paths in
// slow hanging, and a hub timeout of 50ms.
func hangingScraper(t *testing.T, site *hubSite, slow []string, hubs ...string) *Scraper {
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
	return s
}

// discoverReturns runs s.Discover and returns its error. The hanging handlers
// only let go when the client gives up, so Discover returning at all proves the
// hub was cut; the guard only turns a regression into a failure instead of a
// hung test binary and is not a timing assertion.
func discoverReturns(t *testing.T, s *Scraper, ctx context.Context) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- s.Discover(ctx) }()
	select {
	case err := <-done:
		return err
	case <-time.After(time.Minute):
		t.Fatal("Discover still running: the hanging hub was never cut")
		return nil
	}
}

// hangingRun runs discovery with hangingScraper and no run deadline. It
// returns the scraper and the run's error.
func hangingRun(t *testing.T, site *hubSite, slow []string, hubs ...string) (*Scraper, error) {
	t.Helper()
	s := hangingScraper(t, site, slow, hubs...)
	return s, discoverReturns(t, s, context.Background())
}

// One hub whose page never answers is cut at its sub-timeout, counted as a
// failed hub, and the next hub is still scraped.
func TestDiscoverCutsAHangingHubAndScrapesTheNext(t *testing.T) {
	const slowHub = "slow-hub-7"
	site := newHubSite(t, 101)

	s, err := hangingRun(t, site, []string{"/evento/" + slowHub}, slowHub, hubSlug)

	if err == nil {
		t.Error("Discover = nil with a hub that timed out, want an error")
	}
	if s.Stats.Errors != 1 {
		t.Errorf("Stats.Errors = %d, want 1 (the timed-out hub)", s.Stats.Errors)
	}
	if len(s.Stats.Hubs) != 2 {
		t.Fatalf("Hubs = %+v, want both hubs", s.Stats.Hubs)
	}
	checkTimedOutHub(t, s.Stats.Hubs[0], slowHub)
	checkScrapedHub(t, s.Stats.Hubs[1])
}

// checkTimedOutHub expects h to be the named hub, cut at its 50ms sub-timeout
// with no run deadline, so the budget is the whole hub timeout and the error
// names it.
func checkTimedOutHub(t *testing.T, h HubStats, slug string) {
	t.Helper()
	if h.Slug != slug || !errors.Is(h.Err, context.DeadlineExceeded) || !strings.Contains(h.Err.Error(), "timed out after 50ms") {
		t.Errorf("slow hub = %+v, want a timed-out-after-50ms error", h)
	}
}

// checkScrapedHub expects h to be the working hub, scraped with its one session.
func checkScrapedHub(t *testing.T, h HubStats) {
	t.Helper()
	if h.Slug != hubSlug || h.Err != nil || h.SessionsSeen != 1 || h.NewEvents != 1 {
		t.Errorf("hub = %+v, want it scraped with its one session", h)
	}
}

// A hub cut while fetching its sessions' detail pages stops there: it does
// not go on to wait out the request delay for every session left.
func TestDiscoverStopsAHubsSessionsAtItsSubTimeout(t *testing.T) {
	site := newHubSite(t, 101, 102, 103)

	s, err := hangingRun(t, site, []string{"/evento/session-101"}, hubSlug)

	if err == nil || len(s.Stats.Hubs) != 1 || !errors.Is(s.Stats.Hubs[0].Err, context.DeadlineExceeded) {
		t.Fatalf("Discover = %v, hubs %+v; want the hub timed out", err, s.Stats.Hubs)
	}
	site.mu.Lock()
	defer site.mu.Unlock()
	if site.detailFetches[102] != 0 || site.detailFetches[103] != 0 {
		t.Errorf("detail fetches after the cut = %v, want none", site.detailFetches)
	}
}

// Hanging hubs at the front of the list each get only their share of the
// run, not the whole hub timeout, so the last hub is still scraped before the
// run's deadline.
func TestDiscoverSharesTheRunBetweenHubs(t *testing.T) {
	slowHubs := []string{"slow-hub-1", "slow-hub-2", "slow-hub-3"}
	site := newHubSite(t, 101)
	var slowPaths []string
	for _, h := range slowHubs {
		slowPaths = append(slowPaths, "/evento/"+h)
	}
	s := hangingScraper(t, site, slowPaths, append(slowHubs, hubSlug)...)
	// The hub timeout alone would let the first hub use the whole run.
	s.hubTimeout = time.Minute
	s.hubFloor = time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	err := s.Discover(ctx)

	if err == nil || ctx.Err() != nil {
		t.Fatalf("Discover = %v, run context %v; want the slow hubs' errors before the run's deadline", err, ctx.Err())
	}
	if len(s.Stats.Hubs) != 4 {
		t.Fatalf("Hubs = %+v, want all four", s.Stats.Hubs)
	}
	checkSlowHubsTimedOut(t, s.Stats.Hubs[:3])
	last := s.Stats.Hubs[3]
	if last.Slug != hubSlug || last.Err != nil || last.NewEvents != 1 {
		t.Errorf("last hub = %+v, want it scraped with its one session", last)
	}
}

func checkSlowHubsTimedOut(t *testing.T, hubs []HubStats) {
	t.Helper()
	for _, h := range hubs {
		if !errors.Is(h.Err, context.DeadlineExceeded) || !strings.Contains(h.Err.Error(), "timed out after") {
			t.Errorf("slow hub = %+v, want a timed-out error", h)
		}
	}
}

// A hub stopped because the run itself ended is not reported as a hub that
// ran out of its own time.
func TestDiscoverDoesNotCallTheRunsEndAHubTimeout(t *testing.T) {
	const slowHub = "slow-hub-7"
	tests := []struct {
		name    string
		ctx     func() (context.Context, context.CancelFunc)
		wantErr error
	}{
		{
			name: "run cancelled",
			ctx: func() (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(context.Background())
				time.AfterFunc(100*time.Millisecond, cancel)
				return ctx, cancel
			},
			wantErr: context.Canceled,
		},
		{
			name: "run deadline",
			ctx: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), 100*time.Millisecond)
			},
			wantErr: context.DeadlineExceeded,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			site := newHubSite(t, 101)
			s := hangingScraper(t, site, []string{"/evento/" + slowHub}, slowHub)
			// The hub's own budget is far longer than the run.
			s.hubTimeout = time.Minute
			s.hubFloor = time.Minute
			ctx, cancel := tc.ctx()
			defer cancel()

			err := discoverReturns(t, s, ctx)

			if err == nil || len(s.Stats.Hubs) != 1 {
				t.Fatalf("Discover = %v, hubs %+v; want the hub failed", err, s.Stats.Hubs)
			}
			hubErr := s.Stats.Hubs[0].Err
			if !errors.Is(hubErr, tc.wantErr) {
				t.Errorf("hub error = %v, want %v", hubErr, tc.wantErr)
			}
			if hubErr != nil && strings.Contains(hubErr.Error(), "timed out") {
				t.Errorf("hub error = %q, want it not labelled a hub timeout", hubErr)
			}
		})
	}
}

func TestHubBudget(t *testing.T) {
	const limit, floor = 3 * time.Minute, 30 * time.Second
	tests := []struct {
		name        string
		remaining   time.Duration
		hasDeadline bool
		hubsLeft    int
		want        time.Duration
	}{
		{"no run deadline: the hub timeout", 0, false, 20, limit},
		{"share under the hub timeout", 15 * time.Minute, true, 20, 45 * time.Second},
		{"share capped at the hub timeout", 15 * time.Minute, true, 2, limit},
		{"one hub left: the rest of the run, capped", 2 * time.Minute, true, 1, 2 * time.Minute},
		{"one hub left with more than the cap", 10 * time.Minute, true, 1, limit},
		// A fast first hub leaves its unused time to the hubs after it:
		// 15m over 20 hubs is 45s each, but 14m50s left over 19 hubs is
		// about 46.8s.
		{"unused time rolls forward", 14*time.Minute + 50*time.Second, true, 19, 46842 * time.Millisecond},
		{"share below the floor: the floor", 5 * time.Minute, true, 20, floor},
		{"run already over: the floor", -time.Second, true, 3, floor},
		{"no hubs counted: treated as one", time.Minute, true, 0, time.Minute},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := hubBudget(tc.remaining, tc.hasDeadline, tc.hubsLeft, limit, floor); got != tc.want {
				t.Errorf("hubBudget(%v, %v, %d) = %v, want %v", tc.remaining, tc.hasDeadline, tc.hubsLeft, got, tc.want)
			}
		})
	}
}

// The floor never lifts a budget above the hub timeout.
func TestHubBudgetFloorAboveTheHubTimeout(t *testing.T) {
	if got := hubBudget(time.Second, true, 10, 50*time.Millisecond, time.Minute); got != 50*time.Millisecond {
		t.Errorf("hubBudget = %v, want the 50ms hub timeout", got)
	}
}
