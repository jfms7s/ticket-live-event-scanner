package digest

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jfms7s/ticket-live-event-scanner/internal/runs"
)

// errLog is a RunLog whose calls fail.
type errLog struct {
	summaryErr, sinceErr error
}

func (e errLog) Summary(context.Context, int) (runs.Summary, error) {
	return runs.Summary{}, e.summaryErr
}

func (e errLog) Since(context.Context, time.Time) ([]runs.Record, error) {
	return nil, e.sinceErr
}

func TestBuildReportsFailures(t *testing.T) {
	boom := errors.New("boom")
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	tests := []struct {
		name string
		ctx  context.Context
		log  RunLog
		want string
	}{
		{"events query", cancelled, fakeLog{}, "query events"},
		{"run summary", context.Background(), errLog{summaryErr: boom}, "read run log"},
		{"run records", context.Background(), errLog{sinceErr: boom}, "read run log"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := build(tt.ctx, testDB(t), tt.log, sunday, sunday)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("build error = %v, want it to mention %q", err, tt.want)
			}
		})
	}
}

func TestSendWeekReportsABuildFailure(t *testing.T) {
	snd := &recordingSender{}
	err := sendWeek(context.Background(), &Handled{}, testDB(t), errLog{summaryErr: errors.New("boom")}, snd.send, sunday, sunday)
	if err == nil || !strings.Contains(err.Error(), "build digest") {
		t.Errorf("sendWeek error = %v, want a build digest failure", err)
	}
	if len(snd.texts) != 0 {
		t.Errorf("posted %d digests after a failed build, want 0", len(snd.texts))
	}
}

func TestParseEventDate(t *testing.T) {
	tests := []struct {
		in     string
		wantOK bool
		wantHM string
	}{
		{"2025-11-08", true, ""},
		{"2025-11-08T18:30", true, "18:30"},
		{"2025-11-08T18:30:00Z", true, "18:30"},
		{"2025-11-08T00:00", true, ""},
		{"2025-11-08T25:99", true, ""},
		{"2025-11-08 18:30", true, ""},
		{"2025-11", false, ""},
		{"", false, ""},
		{"not-a-date!", false, ""},
	}
	for _, tt := range tests {
		day, hm, ok := parseEventDate(tt.in)
		if ok != tt.wantOK || hm != tt.wantHM {
			t.Errorf("parseEventDate(%q) = (%v, %q, %v), want ok=%v hm=%q", tt.in, day, hm, ok, tt.wantOK, tt.wantHM)
		}
		if ok && day.Location() != lisbon {
			t.Errorf("parseEventDate(%q) day in %v, want Lisbon", tt.in, day.Location())
		}
	}
}

func TestParseTimestamp(t *testing.T) {
	for _, in := range []string{"2025-11-08T10:00:00Z", "2025-11-08 10:00:00", "2025-11-08T10:00:00"} {
		at, ok := parseTimestamp(in)
		if !ok || !at.Equal(time.Date(2025, 11, 8, 10, 0, 0, 0, time.UTC)) {
			t.Errorf("parseTimestamp(%q) = (%v, %v)", in, at, ok)
		}
	}
	if _, ok := parseTimestamp("yesterday"); ok {
		t.Error("parseTimestamp accepted junk")
	}
}

func TestUpcomingOrdersByDayThenTimeThenTitle(t *testing.T) {
	day := time.Date(2025, 11, 10, 0, 0, 0, 0, lisbon)
	d := Digest{Upcoming: []Session{
		{Day: day.AddDate(0, 0, 1), Title: "d"},
		{Day: day, Time: "20:00", Title: "c"},
		{Day: day, Time: "18:00", Title: "b"},
		{Day: day, Time: "18:00", Title: "a"},
	}}
	d.setUpcoming()
	var got []string
	for _, s := range d.Upcoming {
		got = append(got, s.Title)
	}
	if strings.Join(got, "") != "abcd" || d.UpcomingTotal != 4 {
		t.Errorf("order = %v total = %d, want a b c d / 4", got, d.UpcomingTotal)
	}
}
