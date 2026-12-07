package digest

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jfms7s/ticket-live-event-scanner/internal/notifier/telegram"
	"github.com/jfms7s/ticket-live-event-scanner/internal/schedule"
	"github.com/jfms7s/ticket-live-event-scanner/internal/store"
)

// scriptedSender answers its calls with errs in turn (nil, or past the end
// of errs: posted) and counts every call. A call is a post that may have
// gone out, so "never posted twice" is checked on calls, not on texts.
type scriptedSender struct {
	mu    sync.Mutex
	errs  []error
	calls int
	texts []string // the posts that succeeded
	// during, if set, runs inside each call while the post is in flight.
	during func(ctx context.Context)
}

func (s *scriptedSender) send(ctx context.Context, text string) (string, error) {
	s.mu.Lock()
	s.calls++
	var err error
	if len(s.errs) > 0 {
		err, s.errs = s.errs[0], s.errs[1:]
	}
	during := s.during
	s.mu.Unlock()
	if during != nil {
		during(ctx)
	}
	if err == nil && ctx.Err() != nil {
		err = ctx.Err()
	}
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.texts = append(s.texts, text)
	return "m1", nil
}

func (s *scriptedSender) count() (calls, posted int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls, len(s.texts)
}

var errKnown = errors.New("telegram API returned 400: Bad Request: chat not found")

// captureLog sends the log to a buffer for the rest of the test.
func captureLog(t *testing.T) *syncBuffer {
	t.Helper()
	buf := &syncBuffer{}
	prev := log.Writer()
	log.SetOutput(buf)
	t.Cleanup(func() { log.SetOutput(prev) })
	return buf
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// failWrites makes every INSERT (or DELETE) on digests fail, as a full disk
// or a read-only volume would.
func failWrites(t *testing.T, db *sql.DB, op string) {
	t.Helper()
	q := fmt.Sprintf(`CREATE TRIGGER digests_fail_%[1]s BEFORE %[1]s ON digests BEGIN SELECT RAISE(ABORT, 'database or disk is full'); END`, op)
	if _, err := db.Exec(q); err != nil {
		t.Fatal(err)
	}
}

// The week's row cannot be written: nothing is posted, on any tick or
// restart, nor by a --digest-once.
func TestSendIfDueClaimFailsPostsNothing(t *testing.T) {
	db := testDB(t)
	markSent(t, db, "2026-W44")
	failWrites(t, db, "INSERT")
	snd := &scriptedSender{}
	h := &Handled{}

	for _, at := range []string{"2026-11-08 19:00:00", "2026-11-08 19:00:30", "2026-11-08 20:00:00", "2026-11-09 08:00:00"} {
		if err := SendIfDue(context.Background(), h, db, fakeLog{}, snd.send, lis(t, at)); err == nil {
			t.Errorf("%s: SendIfDue hid a failed claim", at)
		}
		// A restart: a new process, nothing remembered.
		if err := SendIfDue(context.Background(), &Handled{}, db, fakeLog{}, snd.send, lis(t, at)); err == nil {
			t.Errorf("%s: SendIfDue after a restart hid a failed claim", at)
		}
	}
	if err := Send(context.Background(), &Handled{}, db, fakeLog{}, snd.send, lis(t, "2026-11-08 19:10:00")); err == nil {
		t.Error("Send hid a failed claim")
	}
	if calls, _ := snd.count(); calls != 0 {
		t.Errorf("posted %d times with the week unclaimable, want 0", calls)
	}
}

// Shutdown in the middle of the post: the week stays claimed, and the next
// start does not post it again.
func TestSendIfDueCancelledDuringTheSendIsNotPostedAgain(t *testing.T) {
	for name, sendErr := range map[string]error{
		"the sender returns the cancellation":       nil,
		"the sender returns an unrelated error":     errors.New("connection reset by peer"),
		"the sender returns a delivery-unknown one": fmt.Errorf("%w: context canceled", telegram.ErrDeliveryUnknown),
	} {
		t.Run(name, func(t *testing.T) {
			db := testDB(t)
			markSent(t, db, "2026-W44")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			snd := &scriptedSender{errs: []error{sendErr}, during: func(context.Context) { cancel() }}

			_ = SendIfDue(ctx, &Handled{}, db, fakeLog{}, snd.send, lis(t, "2026-11-08 19:00:00"))
			if got := sentWeeks(t, db); got != "2026-W44,2026-W45" {
				t.Fatalf("digests = %s after a send cut short, want 2026-W45 still claimed", got)
			}

			snd.during = nil
			for _, at := range []string{"2026-11-08 19:01:00", "2026-11-08 20:00:00", "2026-11-09 08:00:00"} {
				if err := SendIfDue(context.Background(), &Handled{}, db, fakeLog{}, snd.send, lis(t, at)); err != nil {
					t.Fatal(err)
				}
			}
			if calls, _ := snd.count(); calls != 1 {
				t.Errorf("posted %d times, want 1 (the one cut short)", calls)
			}
		})
	}
}

// twoProcesses opens the same database file twice, as the server and a
// `--digest-once` beside it do.
func twoProcesses(t *testing.T) (a, b *sql.DB) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "scanner.db")
	open := func() *sql.DB {
		db, err := store.OpenSQLite(context.Background(), path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		return db
	}
	a, b = open(), open()
	if err := store.Migrate(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	markSent(t, a, "2026-W44")
	return a, b
}

// A --digest-once run while the server is posting the week's digest posts
// nothing: the server's claim is already in the table.
func TestSecondClaimantWhileTheFirstIsPostingPostsNothing(t *testing.T) {
	dbA, dbB := twoProcesses(t)
	sndB := &scriptedSender{}
	var errB error
	sndA := &scriptedSender{during: func(context.Context) {
		errB = Send(context.Background(), &Handled{}, dbB, fakeLog{}, sndB.send, lis(t, "2026-11-08 19:00:30"))
	}}

	if err := SendIfDue(context.Background(), &Handled{}, dbA, fakeLog{}, sndA.send, lis(t, "2026-11-08 19:00:00")); err != nil {
		t.Fatal(err)
	}
	if errB != nil {
		t.Errorf("second claimant: %v, want nil (already claimed)", errB)
	}
	callsA, _ := sndA.count()
	callsB, _ := sndB.count()
	if callsA != 1 || callsB != 0 {
		t.Errorf("posts: server %d, --digest-once %d; want 1 and 0", callsA, callsB)
	}
}

// The server's check and a --digest-once started at the same moment, on two
// database handles: exactly one of them posts.
func TestConcurrentClaimantsPostOnce(t *testing.T) {
	for i := 0; i < 10; i++ {
		dbA, dbB := twoProcesses(t)
		snd := &scriptedSender{}
		start := make(chan struct{})
		errs := make(chan error, 2)
		go func() {
			<-start
			errs <- SendIfDue(context.Background(), &Handled{}, dbA, fakeLog{}, snd.send, lis(t, "2026-11-08 19:00:00"))
		}()
		go func() {
			<-start
			errs <- Send(context.Background(), &Handled{}, dbB, fakeLog{}, snd.send, lis(t, "2026-11-08 19:00:00"))
		}()
		close(start)
		for range 2 {
			if err := <-errs; err != nil {
				t.Errorf("run %d: %v", i, err)
			}
		}
		if calls, _ := snd.count(); calls != 1 {
			t.Fatalf("run %d: posted %d times, want exactly 1", i, calls)
		}
	}
}

// A post that Telegram refused releases the claim: a later tick posts the
// digest once.
func TestSendIfDueKnownFailureReleasesTheClaim(t *testing.T) {
	db := testDB(t)
	markSent(t, db, "2026-W44")
	snd := &scriptedSender{errs: []error{errKnown}}
	h := &Handled{}

	if err := SendIfDue(context.Background(), h, db, fakeLog{}, snd.send, lis(t, "2026-11-08 19:00:00")); err == nil {
		t.Fatal("SendIfDue hid a failed post")
	}
	if got := sentWeeks(t, db); got != "2026-W44" {
		t.Fatalf("digests = %s after a refused post, want the claim released", got)
	}
	for _, at := range []string{"2026-11-08 20:00:00", "2026-11-08 21:00:00", "2026-11-09 08:00:00"} {
		if err := SendIfDue(context.Background(), h, db, fakeLog{}, snd.send, lis(t, at)); err != nil {
			t.Fatal(err)
		}
	}
	if calls, posted := snd.count(); calls != 2 || posted != 1 {
		t.Errorf("calls %d, posted %d; want the refused one and one retry that posted", calls, posted)
	}
	if got := sentWeeks(t, db); got != "2026-W44,2026-W45" {
		t.Errorf("digests = %s, want 2026-W45 recorded", got)
	}
}

// A refused post whose claim cannot be released: the week is skipped (the
// cheap failure), with an ERROR in the log.
func TestSendIfDueReleaseFailsSkipsTheWeek(t *testing.T) {
	db := testDB(t)
	markSent(t, db, "2026-W44")
	failWrites(t, db, "DELETE")
	logs := captureLog(t)
	snd := &scriptedSender{errs: []error{errKnown}}
	h := &Handled{}

	if err := SendIfDue(context.Background(), h, db, fakeLog{}, snd.send, lis(t, "2026-11-08 19:00:00")); err == nil {
		t.Fatal("SendIfDue hid a failed post")
	}
	if !strings.Contains(logs.String(), "ERROR") || !strings.Contains(logs.String(), "2026-W45") {
		t.Errorf("log = %q, want an ERROR naming the skipped week", logs.String())
	}
	for _, at := range []string{"2026-11-08 20:00:00", "2026-11-09 08:00:00"} {
		if err := SendIfDue(context.Background(), h, db, fakeLog{}, snd.send, lis(t, at)); err != nil {
			t.Fatal(err)
		}
		if err := SendIfDue(context.Background(), &Handled{}, db, fakeLog{}, snd.send, lis(t, at)); err != nil {
			t.Fatal(err)
		}
	}
	if calls, _ := snd.count(); calls != 1 {
		t.Errorf("posted %d times, want 1 (the refused one)", calls)
	}
}

// One process never posts a week twice, even if its row disappears from
// the table (a restored backup, a manual delete).
func TestSendIfDueNeverPostsAWeekTwiceInOneProcess(t *testing.T) {
	db := testDB(t)
	markSent(t, db, "2026-W44")
	snd := &scriptedSender{}
	h := &Handled{}

	if err := SendIfDue(context.Background(), h, db, fakeLog{}, snd.send, lis(t, "2026-11-08 19:00:00")); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DELETE FROM digests WHERE week = '2026-W45'`); err != nil {
		t.Fatal(err)
	}
	if err := SendIfDue(context.Background(), h, db, fakeLog{}, snd.send, lis(t, "2026-11-08 20:00:00")); err != nil {
		t.Fatal(err)
	}
	if calls, _ := snd.count(); calls != 1 {
		t.Errorf("posted %d times, want 1", calls)
	}
}

// instantClock lets Retry's pauses pass at once.
type instantClock struct{}

func (instantClock) Now() time.Time { return time.Time{} }
func (instantClock) After(time.Duration) <-chan time.Time {
	c := make(chan time.Time, 1)
	c <- time.Time{}
	return c
}

// The scheduler's retry wrapper (3 tries, 30 s apart) around the check: a
// retry after a refused post claims the week again and posts it; a retry
// after an unknown outcome does not post.
func TestRetryAroundSendIfDue(t *testing.T) {
	unknown := fmt.Errorf("%w: timeout", telegram.ErrDeliveryUnknown)
	for name, tc := range map[string]struct {
		errs               []error
		wantCalls, wantOut int
		wantWeeks          string
	}{
		"refused, then posted":  {errs: []error{errKnown}, wantCalls: 2, wantOut: 1, wantWeeks: "2026-W44,2026-W45"},
		"refused three times":   {errs: []error{errKnown, errKnown, errKnown}, wantCalls: 3, wantOut: 0, wantWeeks: "2026-W44"},
		"unknown outcome":       {errs: []error{unknown}, wantCalls: 1, wantOut: 0, wantWeeks: "2026-W44,2026-W45"},
		"refused, then unknown": {errs: []error{errKnown, unknown}, wantCalls: 2, wantOut: 0, wantWeeks: "2026-W44,2026-W45"},
	} {
		t.Run(name, func(t *testing.T) {
			db := testDB(t)
			markSent(t, db, "2026-W44")
			snd := &scriptedSender{errs: tc.errs}
			h := &Handled{}
			now := lis(t, "2026-11-08 19:00:00")
			_ = schedule.Retry(context.Background(), instantClock{}, 3, 30*time.Second, func(ctx context.Context) error {
				return SendIfDue(ctx, h, db, fakeLog{}, snd.send, now)
			})
			if calls, posted := snd.count(); calls != tc.wantCalls || posted != tc.wantOut {
				t.Errorf("calls %d, posted %d; want %d and %d", calls, posted, tc.wantCalls, tc.wantOut)
			}
			if got := sentWeeks(t, db); got != tc.wantWeeks {
				t.Errorf("digests = %s, want %s", got, tc.wantWeeks)
			}
		})
	}
}

// gatewayErrors answers every request with a 502 from a proxy, standing in
// for the network under the real Telegram client; nothing leaves the test.
type gatewayErrors struct {
	mu    sync.Mutex
	calls int
}

func (g *gatewayErrors) RoundTrip(r *http.Request) (*http.Response, error) {
	g.mu.Lock()
	g.calls++
	g.mu.Unlock()
	if r.Body != nil {
		r.Body.Close()
	}
	return &http.Response{
		StatusCode: http.StatusBadGateway,
		Header:     http.Header{"Content-Type": {"text/html"}},
		Body:       io.NopCloser(strings.NewReader("<html><body><h1>502 Bad Gateway</h1></body></html>")),
		Request:    r,
	}, nil
}

func (g *gatewayErrors) count() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.calls
}

// A 502 on the Sunday post may follow a message that went out: through the
// real Telegram client it keeps the claim, and neither the retries, the
// later ticks, a restart nor a --digest-once post the week again.
func TestSendIfDueGatewayErrorIsNotPostedAgain(t *testing.T) {
	gw := &gatewayErrors{}
	prev := http.DefaultTransport
	http.DefaultTransport = gw
	t.Cleanup(func() { http.DefaultTransport = prev })
	send := func(ctx context.Context, text string) (string, error) {
		return telegram.SendText(ctx, "123:not-a-real-token", "chat", text)
	}

	db := testDB(t)
	markSent(t, db, "2026-W44")
	h := &Handled{}
	sunday := lis(t, "2026-11-08 19:00:00")
	_ = schedule.Retry(context.Background(), instantClock{}, 3, 30*time.Second, func(ctx context.Context) error {
		return SendIfDue(ctx, h, db, fakeLog{}, send, sunday)
	})
	if n := gw.count(); n != 1 {
		t.Fatalf("Sunday tick posted %d times, want 1 (the 502)", n)
	}
	if got := sentWeeks(t, db); got != "2026-W44,2026-W45" {
		t.Fatalf("digests = %s after a 502, want 2026-W45 still claimed", got)
	}

	for _, at := range []string{"2026-11-08 20:00:00", "2026-11-08 23:00:00", "2026-11-09 08:00:00", "2026-11-09 18:00:00"} {
		if err := SendIfDue(context.Background(), h, db, fakeLog{}, send, lis(t, at)); err != nil {
			t.Fatal(err)
		}
		if err := SendIfDue(context.Background(), &Handled{}, db, fakeLog{}, send, lis(t, at)); err != nil {
			t.Fatal(err)
		}
	}
	if err := Send(context.Background(), &Handled{}, db, fakeLog{}, send, lis(t, "2026-11-08 21:00:00")); err != nil {
		t.Fatal(err)
	}
	if n := gw.count(); n != 1 {
		t.Errorf("posted %d times in all, want 1 (the 502)", n)
	}
}

// A Sunday missed by more than the catch-up window is skipped, and that is
// logged once, not at every hourly tick.
func TestSendIfDueSkipsAMissPastTheWindowAndLogsItOnce(t *testing.T) {
	db := testDB(t)
	markSent(t, db, "2026-W44")
	logs := captureLog(t)
	snd := &scriptedSender{}
	h := &Handled{}

	for _, at := range []string{"2026-11-09 19:00:00", "2026-11-09 20:00:00", "2026-11-10 09:00:00", "2026-11-15 18:00:00"} {
		if err := SendIfDue(context.Background(), h, db, fakeLog{}, snd.send, lis(t, at)); err != nil {
			t.Fatal(err)
		}
	}
	if calls, _ := snd.count(); calls != 0 {
		t.Errorf("posted %d times past the window, want 0", calls)
	}
	if n := strings.Count(logs.String(), "2026-W45"); n != 1 {
		t.Errorf("the skipped week is logged %d times, want once:\n%s", n, logs.String())
	}

	// The next Sunday's goes out as usual.
	if err := SendIfDue(context.Background(), h, db, fakeLog{}, snd.send, lis(t, "2026-11-15 19:00:00")); err != nil {
		t.Fatal(err)
	}
	if calls, _ := snd.count(); calls != 1 {
		t.Errorf("posted %d times on the next Sunday, want 1", calls)
	}
}

// A row from the future (a wrong clock, a manual insert) does not silence
// the digest; it is warned about once.
func TestSendIfDueIgnoresARowFromTheFuture(t *testing.T) {
	db := testDB(t)
	markSent(t, db, "2026-W44")
	markSent(t, db, "2027-W10")
	logs := captureLog(t)
	snd := &scriptedSender{}
	h := &Handled{}

	for _, at := range []string{"2026-11-08 19:00:00", "2026-11-08 20:00:00", "2026-11-09 08:00:00"} {
		if err := SendIfDue(context.Background(), h, db, fakeLog{}, snd.send, lis(t, at)); err != nil {
			t.Fatal(err)
		}
	}
	if calls, _ := snd.count(); calls != 1 {
		t.Errorf("posted %d times, want 1", calls)
	}
	if n := strings.Count(logs.String(), "2027-W10"); n != 1 {
		t.Errorf("the future row is warned about %d times, want once:\n%s", n, logs.String())
	}
}

// With only a row from the future, the install counts as never having sent
// one: Sunday evening's digest goes out.
func TestSendIfDueOnlyAFutureRowIsAFirstDeployment(t *testing.T) {
	db := testDB(t)
	markSent(t, db, "2030-W01")
	snd := &scriptedSender{}
	h := &Handled{}
	for _, at := range []string{"2026-11-11 12:00:00", "2026-11-15 19:00:00", "2026-11-15 20:00:00"} {
		if err := SendIfDue(context.Background(), h, db, fakeLog{}, snd.send, lis(t, at)); err != nil {
			t.Fatal(err)
		}
	}
	if calls, _ := snd.count(); calls != 1 {
		t.Errorf("posted %d times, want 1 (Sunday 19:00)", calls)
	}
}
