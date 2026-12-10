package job

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jfms7s/ticket-live-event-scanner/internal/outbox"
	"github.com/jfms7s/ticket-live-event-scanner/internal/runs"
	"github.com/jfms7s/ticket-live-event-scanner/internal/scraper/config"
	"github.com/jfms7s/ticket-live-event-scanner/internal/store"
)

func testDeps(t *testing.T, hubs ...string) Deps {
	t.Helper()
	db, err := store.Open(context.Background(), store.Options{Path: filepath.Join(t.TempDir(), "scanner.db"), AllowEmpty: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return Deps{
		Config: config.Config{UserAgent: "test", HubPages: hubs},
		DB:     db,
		Queue:  &outbox.Queue{DB: db},
	}
}

func recordedRuns(t *testing.T, db *sql.DB) []runs.Record {
	t.Helper()
	recs, err := runs.NewReader(runs.SQLStore{DB: db}).Since(context.Background(), time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	return recs
}

func TestShouldRecord(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		want bool
	}{
		"success":            {nil, true},
		"a hub failed":       {errors.New("discovery failed: 1 error(s)"), true},
		"timed out":          {fmt.Errorf("discovery failed: %w", context.DeadlineExceeded), true},
		"shutdown":           {context.Canceled, false},
		"wrapped shutdown":   {fmt.Errorf("discovery failed: %w", context.Canceled), false},
		"no enabled watches": {errors.New("no enabled watch"), true},
	} {
		if got := shouldRecord(tc.err); got != tc.want {
			t.Errorf("%s: shouldRecord = %v, want %v", name, got, tc.want)
		}
	}
}

func TestScrapeFailsWithoutAnEnabledWatch(t *testing.T) {
	d := testDeps(t)
	err := Scrape(context.Background(), d)
	if err == nil || !strings.Contains(err.Error(), "no enabled watch") {
		t.Fatalf("Scrape = %v, want the no-enabled-watch error", err)
	}
	if recs := recordedRuns(t, d.DB); len(recs) != 0 {
		t.Errorf("recorded %+v, want nothing: no hub was configured", recs)
	}
}

// A hub slug without an event ID fails before any request is made, so the
// run reaches the discovery error path and its run record without a network.
func TestScrapeRecordsAFailedRun(t *testing.T) {
	d := testDeps(t, "no-id-here")
	err := Scrape(context.Background(), d)
	if err == nil || !strings.Contains(err.Error(), "discovery failed") {
		t.Fatalf("Scrape = %v, want a discovery failure", err)
	}
	recs := recordedRuns(t, d.DB)
	if len(recs) != 1 || !recs[0].Failed() || recs[0].HubSlug != "no-id-here" {
		t.Errorf("recorded %+v, want one failed record for the hub", recs)
	}
}

// A run cut short by shutdown is not the hubs' failure and is not recorded.
func TestScrapeDoesNotRecordAShutdown(t *testing.T) {
	d := testDeps(t, "no-id-here")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := Scrape(ctx, d)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Scrape = %v, want context.Canceled", err)
	}
	if recs := recordedRuns(t, d.DB); len(recs) != 0 {
		t.Errorf("recorded %+v after a shutdown, want nothing", recs)
	}
}

func TestDigestIsSkippedWithoutATelegramChannel(t *testing.T) {
	d := testDeps(t)
	if err := Digest(context.Background(), d); err != nil {
		t.Errorf("Digest = %v, want nil", err)
	}
	if err := DigestIfDue(context.Background(), d); err != nil {
		t.Errorf("DigestIfDue = %v, want nil", err)
	}
}

// Digest posts once however often it runs in the same week (the handled
// weeks are the process's).
func TestDigestPostsOnce(t *testing.T) {
	d := testDeps(t)
	var posts int
	d.SendDigest = func(context.Context, string) (string, error) {
		posts++
		return "m1", nil
	}

	for range 2 {
		if err := Digest(context.Background(), d); err != nil {
			t.Fatal(err)
		}
	}
	if posts != 1 {
		t.Fatalf("posted %d digests, want 1", posts)
	}
}

// Whether a digest is due depends on the clock, so this only checks that a
// run against a migrated database goes through without error.
func TestDigestIfDueRuns(t *testing.T) {
	d := testDeps(t)
	d.SendDigest = func(context.Context, string) (string, error) { return "m1", nil }
	if err := DigestIfDue(context.Background(), d); err != nil {
		t.Fatal(err)
	}
}
