package schedule

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

var lisbon = func() *time.Location {
	l, err := time.LoadLocation("Europe/Lisbon")
	if err != nil {
		panic(err)
	}
	return l
}()

func utc(y int, m time.Month, d, h, min int) time.Time {
	return time.Date(y, m, d, h, min, 0, 0, time.UTC)
}

func TestHourlyFiresAtTheTopOfTheNextHour(t *testing.T) {
	next := Hourly()
	for in, want := range map[time.Time]time.Time{
		utc(2026, 11, 4, 10, 0):  utc(2026, 11, 4, 11, 0),
		utc(2026, 11, 4, 10, 59): utc(2026, 11, 4, 11, 0),
		utc(2026, 11, 4, 23, 30): utc(2026, 11, 5, 0, 0),
	} {
		if got := next(in); !got.Equal(want) {
			t.Errorf("Hourly()(%v) = %v, want %v", in, got, want)
		}
	}
}

func TestDailyAtFiresOnceADay(t *testing.T) {
	next := DailyAt(time.UTC, 3, 30)
	for in, want := range map[time.Time]time.Time{
		utc(2026, 11, 4, 2, 0):   utc(2026, 11, 4, 3, 30),
		utc(2026, 11, 4, 3, 29):  utc(2026, 11, 4, 3, 30),
		utc(2026, 11, 4, 3, 30):  utc(2026, 11, 5, 3, 30), // on the tick: tomorrow
		utc(2026, 11, 4, 23, 59): utc(2026, 11, 5, 3, 30),
		utc(2026, 12, 31, 4, 0):  utc(2027, 1, 1, 3, 30),
	} {
		if got := next(in); !got.Equal(want) {
			t.Errorf("DailyAt(UTC, 3, 30)(%v) = %v, want %v", in, got, want)
		}
	}
}

// fakeClock advances only when told to; After fires when the clock reaches
// the deadline.
type fakeClock struct {
	mu      sync.Mutex
	now     time.Time
	waiters []waiter
}

type waiter struct {
	at time.Time
	ch chan time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) After(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch := make(chan time.Time, 1)
	at := c.now.Add(d)
	if d <= 0 {
		ch <- c.now
		return ch
	}
	c.waiters = append(c.waiters, waiter{at, ch})
	return ch
}

// advance moves the clock to t and fires the timers that are due.
func (c *fakeClock) advance(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = t
	rest := c.waiters[:0]
	for _, w := range c.waiters {
		if !w.at.After(t) {
			w.ch <- t
		} else {
			rest = append(rest, w)
		}
	}
	c.waiters = rest
}

func (c *fakeClock) waiting() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.waiters)
}

type runs struct {
	mu sync.Mutex
	at []time.Time
}

func (r *runs) add(t time.Time) {
	r.mu.Lock()
	r.at = append(r.at, t)
	r.mu.Unlock()
}

func (r *runs) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.at)
}

func eventually(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("condition not met in time")
}

func start(t *testing.T, clock *fakeClock, job Job, next Next, atStart bool) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { Run(ctx, clock, job, next, atStart); close(done) }()
	return func() { cancel(); <-done }
}

// expectRunAtStartThenTwoTicks checks r saw a run at start, then one at 11:00
// and one at 12:00 as the clock reaches them.
func expectRunAtStartThenTwoTicks(t *testing.T, clock *fakeClock, r *runs) {
	t.Helper()
	eventually(t, func() bool { return r.count() == 1 && clock.waiting() == 1 })
	clock.advance(utc(2026, 11, 4, 11, 0))
	eventually(t, func() bool { return r.count() == 2 && clock.waiting() == 1 })
	clock.advance(utc(2026, 11, 4, 12, 0))
	eventually(t, func() bool { return r.count() == 3 })
}

// startScripted runs an hourly job, at start, that records the clock at each
// run and then calls behave with the number of runs so far.
func startScripted(t *testing.T, clock *fakeClock, behave func(n int) error) (*runs, func()) {
	t.Helper()
	r := &runs{}
	job := Job{Name: "scrape", Run: func(context.Context) error {
		r.add(clock.Now())
		return behave(r.count())
	}}
	return r, start(t, clock, job, Hourly(), true)
}

// startRecording runs an hourly job that records the clock at each run.
func startRecording(t *testing.T, clock *fakeClock, name string, atStart bool) (*runs, func()) {
	t.Helper()
	r := &runs{}
	job := Job{Name: name, Run: func(context.Context) error { r.add(clock.Now()); return nil }}
	return r, start(t, clock, job, Hourly(), atStart)
}

func TestRunsAtStartThenAtEachTick(t *testing.T) {
	clock := &fakeClock{now: utc(2026, 11, 4, 10, 20)}
	r, stop := startRecording(t, clock, "scrape", true)
	defer stop()

	expectRunAtStartThenTwoTicks(t, clock, r)
}

func TestDoesNotRunAtStartWhenNotAsked(t *testing.T) {
	clock := &fakeClock{now: utc(2026, 11, 4, 10, 20)}
	r, stop := startRecording(t, clock, "digest", false)
	defer stop()
	eventually(t, func() bool { return clock.waiting() == 1 })
	if r.count() != 0 {
		t.Errorf("ran %d times before the first tick", r.count())
	}
}

// A run that outlasts the interval makes the tick it spanned disappear: the
// next run is at the next hour after it ended, never back to back.
func TestALongRunSkipsTheTicksItSpanned(t *testing.T) {
	clock := &fakeClock{now: utc(2026, 11, 4, 10, 50)}
	release := make(chan struct{})
	r, stop := startScripted(t, clock, func(n int) error {
		if n == 2 {
			<-release
		}
		return nil
	})
	defer stop()

	eventually(t, func() bool { return r.count() == 1 && clock.waiting() == 1 })
	clock.advance(utc(2026, 11, 4, 11, 0)) // run 2 starts and blocks
	eventually(t, func() bool { return r.count() == 2 })
	clock.advance(utc(2026, 11, 4, 12, 5)) // the 12:00 tick passes while run 2 is busy
	close(release)
	eventually(t, func() bool { return clock.waiting() == 1 })
	if r.count() != 2 {
		t.Fatalf("a run started for the tick that fell inside the busy run: %d runs", r.count())
	}
	clock.advance(utc(2026, 11, 4, 13, 0))
	eventually(t, func() bool { return r.count() == 3 })
}

// A timer that fires slightly before the tick must not run the job early or
// twice: the loop looks at the clock again and waits out the rest.
func TestAnEarlyTimerDoesNotRunEarlyOrTwice(t *testing.T) {
	clock := &fakeClock{now: utc(2026, 11, 4, 10, 20)}
	r, stop := startRecording(t, clock, "scrape", false)
	defer stop()
	eventually(t, func() bool { return clock.waiting() == 1 })
	early := utc(2026, 11, 4, 10, 59).Add(59*time.Second + 900*time.Millisecond)
	clock.advance(early)
	eventually(t, func() bool { return clock.waiting() == 1 })
	if r.count() != 0 {
		t.Fatalf("ran %d times before the tick", r.count())
	}
	clock.advance(utc(2026, 11, 4, 11, 0))
	eventually(t, func() bool { return r.count() == 1 && clock.waiting() == 1 })
	clock.advance(utc(2026, 11, 4, 11, 0).Add(time.Millisecond))
	time.Sleep(20 * time.Millisecond)
	if r.count() != 1 {
		t.Errorf("the 11:00 tick ran %d times", r.count())
	}
}

// A clock stepped back during the wait (NTP) must not leave the job
// sleeping for the stale interval: it still runs when the clock reads 11:00.
func TestAClockStepBackwardsDoesNotDelayTheTick(t *testing.T) {
	clock := &fakeClock{now: utc(2026, 11, 4, 10, 2)}
	r, stop := startRecording(t, clock, "scrape", false)
	defer stop()
	eventually(t, func() bool { return clock.waiting() == 1 })
	clock.advance(utc(2026, 11, 4, 10, 3)) // a normal minute passes
	eventually(t, func() bool { return clock.waiting() == 1 })
	clock.advance(utc(2026, 11, 4, 7, 3)) // stepped back three hours
	eventually(t, func() bool { return clock.waiting() == 1 })
	if r.count() != 0 {
		t.Fatalf("ran %d times at 07:03", r.count())
	}
	clock.advance(utc(2026, 11, 4, 11, 0))
	eventually(t, func() bool { return r.count() == 1 })
}

func TestAFailingOrPanickingRunDoesNotStopTheLoop(t *testing.T) {
	clock := &fakeClock{now: utc(2026, 11, 4, 10, 20)}
	r, stop := startScripted(t, clock, func(n int) error {
		switch n {
		case 1:
			return errors.New("boom")
		case 2:
			panic("kaboom")
		}
		return nil
	})
	defer stop()
	expectRunAtStartThenTwoTicks(t, clock, r)
}

func TestTheRunGetsItsTimeout(t *testing.T) {
	clock := &fakeClock{now: utc(2026, 11, 4, 10, 20)}
	got := make(chan time.Duration, 1)
	job := Job{Name: "scrape", Timeout: 15 * time.Minute, Run: func(ctx context.Context) error {
		dl, ok := ctx.Deadline()
		if !ok {
			got <- 0
		} else {
			got <- time.Until(dl)
		}
		return nil
	}}
	stop := start(t, clock, job, Hourly(), true)
	defer stop()
	if d := <-got; d <= 14*time.Minute || d > 15*time.Minute {
		t.Errorf("run deadline in %v, want about 15m", d)
	}
}

func TestStopsWhileWaitingAndWhileRunning(t *testing.T) {
	clock := &fakeClock{now: utc(2026, 11, 4, 10, 20)}
	stop := start(t, clock, Job{Name: "x", Run: func(context.Context) error { return nil }}, Hourly(), false)
	eventually(t, func() bool { return clock.waiting() == 1 })
	stop() // returns: Run noticed the cancelled context while waiting

	started := make(chan struct{})
	job := Job{Name: "y", Run: func(ctx context.Context) error {
		close(started)
		<-ctx.Done()
		return ctx.Err()
	}}
	stop2 := start(t, clock, job, Hourly(), true)
	<-started
	stop2() // returns: the run saw the cancel and Run did not start another
}

// retryAsync runs Retry (3 attempts, 30s apart) in the background and
// delivers its result on the returned channel.
func retryAsync(clock *fakeClock, fn func() error) <-chan error {
	done := make(chan error, 1)
	go func() {
		done <- Retry(context.Background(), clock, 3, 30*time.Second, func(context.Context) error { return fn() })
	}()
	return done
}

func TestRetryStopsAtTheFirstSuccess(t *testing.T) {
	clock := &fakeClock{now: utc(2026, 11, 8, 19, 0)}
	calls := 0
	done := retryAsync(clock, func() error {
		calls++
		if calls < 2 {
			return errors.New("boom")
		}
		return nil
	})
	eventually(t, func() bool { return clock.waiting() == 1 })
	clock.advance(utc(2026, 11, 8, 19, 1))
	if err := <-done; err != nil || calls != 2 {
		t.Errorf("err %v after %d calls, want success on the second", err, calls)
	}
}

func TestRetryGivesUpWithTheLastError(t *testing.T) {
	clock := &fakeClock{now: utc(2026, 11, 8, 19, 0)}
	calls := 0
	done := retryAsync(clock, func() error {
		calls++
		return fmt.Errorf("fail %d", calls)
	})
	for i := 1; i <= 2; i++ {
		eventually(t, func() bool { return clock.waiting() == 1 })
		clock.advance(utc(2026, 11, 8, 19, i))
	}
	if err := <-done; err == nil || err.Error() != "fail 3" || calls != 3 {
		t.Errorf("err %v after %d calls, want fail 3 after 3", err, calls)
	}
}

func TestSystemClockTellsTimeAndFires(t *testing.T) {
	var c Clock = System{}
	if d := time.Since(c.Now()); d < 0 || d > time.Minute {
		t.Errorf("System.Now is %v off the wall clock", d)
	}
	select {
	case <-c.After(time.Millisecond):
	case <-time.After(2 * time.Second):
		t.Fatal("System.After(1ms) did not fire")
	}
}

// A clock stepped back during a run must not make the tick that just ran
// fire again: the next tick is computed from the tick just run.
func TestAClockStepBackDuringARunDoesNotRepeatTheTick(t *testing.T) {
	clock := &fakeClock{now: utc(2026, 11, 4, 10, 50)}
	r := &runs{}
	job := Job{Name: "scrape", Run: func(context.Context) error {
		r.add(clock.Now())
		clock.advance(utc(2026, 11, 4, 10, 30)) // NTP steps the clock back
		return nil
	}}
	stop := start(t, clock, job, Hourly(), false)
	defer stop()
	eventually(t, func() bool { return clock.waiting() == 1 })
	clock.advance(utc(2026, 11, 4, 11, 0))
	eventually(t, func() bool { return r.count() == 1 && clock.waiting() == 1 })
	clock.advance(utc(2026, 11, 4, 11, 0))
	time.Sleep(20 * time.Millisecond)
	if r.count() != 1 {
		t.Fatalf("the 11:00 tick ran %d times after the clock stepped back", r.count())
	}
	clock.advance(utc(2026, 11, 4, 12, 0))
	eventually(t, func() bool { return r.count() == 2 })
}

func TestRetryStopsWhenCancelledDuringThePause(t *testing.T) {
	clock := &fakeClock{now: utc(2026, 11, 8, 19, 0)}
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	done := make(chan error, 1)
	go func() {
		done <- Retry(ctx, clock, 3, 30*time.Second, func(context.Context) error {
			calls++
			return errors.New("boom")
		})
	}()
	eventually(t, func() bool { return clock.waiting() == 1 })
	cancel()
	if err := <-done; err == nil || err.Error() != "boom" || calls != 1 {
		t.Errorf("err %v after %d calls, want boom after 1", err, calls)
	}
}
