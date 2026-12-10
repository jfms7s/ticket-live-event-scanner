package discovery

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestIsFutureSession(t *testing.T) {
	tests := []struct {
		start string
		want  bool
	}{
		{"2026-11-03", true},
		{"2026-11-03T08:00", true},
		{"2026-11-04", true},
		{"2026-11-02", false},
		{"2026-11-02T23:59", false},
		{"2026-11", false},
		{"", false},
		{"not-a-date!", false},
	}
	for _, tt := range tests {
		if got := isFutureSession(tt.start, "2026-11-03"); got != tt.want {
			t.Errorf("isFutureSession(%q) = %v, want %v", tt.start, got, tt.want)
		}
	}
}

func TestSleep(t *testing.T) {
	if err := sleep(context.Background(), time.Millisecond); err != nil {
		t.Errorf("sleep = %v, want nil after the delay", err)
	}

	done, cancel := context.WithCancel(context.Background())
	cancel()
	if err := sleep(done, time.Hour); !errors.Is(err, context.Canceled) {
		t.Errorf("sleep with a done context = %v, want context.Canceled at once", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
	defer cancel()
	if err := sleep(ctx, time.Hour); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("sleep cut mid-wait = %v, want context.DeadlineExceeded", err)
	}
}

func TestDiscoverStopsWhenTheRunContextIsDone(t *testing.T) {
	s := hangingScraper(t, newHubSite(t, 101), nil, hubSlug)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.Discover(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("Discover = %v, want context.Canceled", err)
	}
	if len(s.Stats.Hubs) != 0 {
		t.Errorf("Hubs = %+v, want none scraped", s.Stats.Hubs)
	}
}
