package deliver

import (
	"context"
	"errors"
	"log"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jfms7s/ticket-live-event-scanner/internal/event"
	"github.com/jfms7s/ticket-live-event-scanner/internal/outbox"
)

// captureLog collects what the package logs until the test ends.
func captureLog(t *testing.T) *strings.Builder {
	t.Helper()
	var buf strings.Builder
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return &buf
}

func TestSleepWaitsForTheDurationOrTheContext(t *testing.T) {
	if err := sleep(context.Background(), 0); err != nil {
		t.Errorf("sleep(0) = %v, want nil", err)
	}
	if err := sleep(context.Background(), 5*time.Millisecond); err != nil {
		t.Errorf("sleep(5ms) = %v, want nil", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := sleep(ctx, 0); !errors.Is(err, context.Canceled) {
		t.Errorf("sleep(0) on a cancelled ctx = %v, want Canceled", err)
	}
	if err := sleep(ctx, time.Hour); !errors.Is(err, context.Canceled) {
		t.Errorf("sleep(1h) on a cancelled ctx = %v, want Canceled", err)
	}
}

// Run delivers what is due, wakes on a nudge, goes straight on after a full
// batch, and stops when its context is cancelled.
func TestRunDeliversOnNudgeAndStopsOnCancel(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.q.EnqueueDiscovered(ctx, disc(1))
	f.q.EnqueueDiscovered(ctx, disc(2))

	var mu sync.Mutex
	var sent []int64
	delivered := make(chan int64, 4)
	send := func(_ context.Context, d event.Discovered) (string, error) {
		mu.Lock()
		sent = append(sent, d.EventID)
		mu.Unlock()
		delivered <- d.EventID
		return "m", nil
	}
	p := f.poller(Senders{Telegram: send})
	p.BatchSize = 1 // a full batch of one: the second row follows without waiting
	p.Interval = time.Hour
	done := make(chan struct{})
	go func() { p.Run(ctx); close(done) }()

	for i := 0; i < 2; i++ {
		select {
		case <-delivered:
		case <-time.After(5 * time.Second):
			t.Fatalf("row %d was not delivered", i+1)
		}
	}
	f.q.EnqueueDiscovered(ctx, disc(3))
	p.Nudge()
	p.Nudge() // a second nudge while one is pending must not block
	select {
	case id := <-delivered:
		if id != 3 {
			t.Errorf("delivered event %d after the nudge, want 3", id)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the nudge did not wake the poller")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop after its context was cancelled")
	}
}

func TestRunLogsAPassThatFailsAndKeepsPolling(t *testing.T) {
	f := newFixture(t)
	buf := captureLog(t)
	f.db.Close()
	p := f.poller(Senders{Telegram: (&tg{}).send})
	p.Interval = 5 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	p.Run(ctx)
	if !strings.Contains(buf.String(), "ERROR delivering notifications: select due notifications") {
		t.Errorf("log = %q, want the failed pass logged", buf.String())
	}
}

func TestPassTurnsAPanicOutsideTheSenderIntoAnError(t *testing.T) {
	f := newFixture(t)
	p := f.poller(Senders{Telegram: (&tg{}).send})
	p.Now = func() time.Time { panic("clock broke") }
	if _, err := p.pass(context.Background()); err == nil || !strings.Contains(err.Error(), "panic: clock broke") {
		t.Errorf("pass() error = %v, want the panic as an error", err)
	}
}

func TestProcessDueWithNoSendersTakesNothing(t *testing.T) {
	f := newFixture(t)
	buf := captureLog(t)
	f.q.EnqueueDiscovered(context.Background(), disc(1))
	p := f.poller(Senders{})
	for i := 0; i < 2; i++ {
		if n, err := p.ProcessDue(context.Background()); n != 0 || err != nil {
			t.Fatalf("ProcessDue() = %d, %v, want 0, nil", n, err)
		}
	}
	if got := strings.Count(buf.String(), "channel is disabled"); got != 1 {
		t.Errorf("disabled warning logged %d times, want once", got)
	}
}

func TestProcessDueFailsOnAClosedDatabase(t *testing.T) {
	f := newFixture(t)
	p := f.poller(Senders{Telegram: (&tg{}).send})
	f.db.Close()
	if _, err := p.ProcessDue(context.Background()); err == nil || !strings.Contains(err.Error(), "select due notifications") {
		t.Errorf("ProcessDue() error = %v, want the select error", err)
	}
}

func TestSendersFailCleanlyForUnknownChannelsAndMissingEvents(t *testing.T) {
	f := newFixture(t)
	p := f.poller(Senders{Telegram: (&tg{}).send, Email: (&mail{}).send})
	ctx := context.Background()

	send, ok := p.sender("sms")
	if _, err := send(ctx, 1); !ok || err == nil || !strings.Contains(err.Error(), `unknown notification channel "sms"`) {
		t.Errorf("unknown channel: ok=%v, error=%v", ok, err)
	}
	for _, channel := range []string{outbox.ChannelTelegram, outbox.ChannelEmail} {
		send, _ := p.sender(channel)
		if _, err := send(ctx, 404); !errors.Is(err, errEventGone) {
			t.Errorf("%s sender for a missing event: error = %v, want errEventGone", channel, err)
		}
	}
	if _, ok := f.poller(Senders{}).sender(outbox.ChannelEmail); ok {
		t.Error("email sender reported enabled without a sender")
	}
}

func TestSendersReportAnUnreadableEvent(t *testing.T) {
	f := newFixture(t)
	p := f.poller(Senders{Telegram: (&tg{}).send})
	f.db.Close()
	send, _ := p.sender(outbox.ChannelTelegram)
	if _, err := send(context.Background(), 1); err == nil || !strings.Contains(err.Error(), "load event 1") {
		t.Errorf("error = %v, want the wrapped load error", err)
	}
}

func TestProcessLeavesADisabledChannelsRowAlone(t *testing.T) {
	f := newFixture(t)
	f.q.EnqueueDiscovered(context.Background(), disc(1))
	p := f.poller(Senders{})
	p.process(context.Background(), row{id: 1, eventID: 1, channel: outbox.ChannelTelegram})
	if got := f.rows(t, 1, "telegram"); got[0].attempts != 0 {
		t.Errorf("row = %+v, want no attempt counted", got[0])
	}
}

func TestAMissingEventParksTheRowAtOnce(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.q.EnqueueDiscovered(ctx, disc(1))
	f.db.Exec(`PRAGMA foreign_keys = OFF`)
	f.db.Exec(`DELETE FROM events WHERE id = 1`)
	s := &tg{}
	f.poller(Senders{Telegram: s.send}).ProcessDue(ctx)
	got := f.rows(t, 1, "telegram")
	if len(got) != 1 || got[0].status != "failed" || got[0].err != errEventGone.Error() || len(s.sent) != 0 {
		t.Errorf("rows = %+v, sent %v; want parked as failed without a send", got, s.sent)
	}
}

func TestAShutdownDuringASendLeavesTheRowDue(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	f.q.EnqueueDiscovered(ctx, disc(1))
	send := func(context.Context, event.Discovered) (string, error) {
		cancel()
		return "", errors.New("interrupted")
	}
	f.poller(Senders{Telegram: send}).ProcessDue(ctx)
	got := f.rows(t, 1, "telegram")[0]
	if got.status != "pending" || got.attempts != 1 || got.err != "" {
		t.Errorf("row = %+v, want pending with the attempt counted and no failure recorded", got)
	}
}

// When the database goes away mid-send the outcome cannot be written; that
// is logged, never panicked on.
func TestAnOutcomeThatCannotBeRecordedIsLogged(t *testing.T) {
	tests := []struct {
		name     string
		attempts int
		err      error
		want     string
	}{
		{"success", 0, nil, "was sent but not recorded"},
		{"retry", 0, errors.New("boom"), "scheduling the retry of notification"},
		{"parking", outbox.MaxAttempts - 1, errors.New("boom"), "parking notification"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			buf := captureLog(t)
			ctx := context.Background()
			f.q.EnqueueDiscovered(ctx, disc(1))
			f.db.Exec(`UPDATE notifications SET attempts = ?`, tt.attempts)
			send := func(context.Context, event.Discovered) (string, error) {
				f.db.Close()
				return "m1", tt.err
			}
			f.poller(Senders{Telegram: send}).ProcessDue(ctx)
			if !strings.Contains(buf.String(), tt.want) {
				t.Errorf("log = %q, want it to contain %q", buf.String(), tt.want)
			}
		})
	}
}

func TestAnAttemptThatCannotBeCountedIsNotSent(t *testing.T) {
	f := newFixture(t)
	buf := captureLog(t)
	s := &tg{}
	f.poller(Senders{Telegram: s.send}).process(context.Background(), row{id: 1, eventID: 1, channel: outbox.ChannelTelegram})
	if len(s.sent) != 0 {
		t.Errorf("sent %v before the attempt was recorded", s.sent)
	}
	f.db.Close()
	f.poller(Senders{Telegram: s.send}).process(context.Background(), row{id: 1, eventID: 1, channel: outbox.ChannelTelegram})
	if len(s.sent) != 0 || !strings.Contains(buf.String(), "ERROR starting notification 1") {
		t.Errorf("sent %v, log %q; want no send and the start error logged", s.sent, buf.String())
	}
}

func TestARowThatIsNoLongerPendingIsNotRecordedAgain(t *testing.T) {
	f := newFixture(t)
	buf := captureLog(t)
	ctx := context.Background()
	f.q.EnqueueDiscovered(ctx, disc(1))
	f.db.Exec(`UPDATE notifications SET status = 'sent', next_attempt_at = NULL`)
	p := f.poller(Senders{Telegram: (&tg{}).send})
	r := row{id: 1, eventID: 1, channel: outbox.ChannelTelegram}
	p.recordSuccess(ctx, r, "m1")
	p.recordFailure(ctx, r, outbox.MaxAttempts, errors.New("late"))
	if strings.Contains(buf.String(), "Sent ") || strings.Contains(buf.String(), "Giving up") {
		t.Errorf("log = %q, want nothing recorded for a settled row", buf.String())
	}
}

// runtime.Goexit cannot be recovered: it is logged and the goroutine ends.
func TestAGoexitingSenderIsLogged(t *testing.T) {
	buf := captureLog(t)
	done := make(chan struct{})
	go func() {
		defer close(done)
		sendRecovering(context.Background(), func(context.Context, int64) (string, error) {
			runtime.Goexit()
			return "", nil
		}, row{id: 7, channel: outbox.ChannelEmail})
		t.Error("sendRecovering returned after Goexit")
	}()
	<-done
	if !strings.Contains(buf.String(), "the email sender called runtime.Goexit on notification 7") {
		t.Errorf("log = %q", buf.String())
	}
}
