package shutdown

import (
	"testing"
	"time"
)

func TestWaitOrTimeoutDone(t *testing.T) {
	done := make(chan struct{})
	close(done)
	if !WaitOrTimeout(done, time.Second) {
		t.Fatal("WaitOrTimeout = false for a closed channel, want true")
	}
}

func TestWaitOrTimeoutTimesOut(t *testing.T) {
	start := time.Now()
	if WaitOrTimeout(make(chan struct{}), 20*time.Millisecond) {
		t.Fatal("WaitOrTimeout = true for a channel never closed, want false")
	}
	if elapsed := time.Since(start); elapsed < 20*time.Millisecond {
		t.Errorf("returned after %v, before the timeout", elapsed)
	}
}
