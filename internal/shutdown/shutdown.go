// Package shutdown holds the small piece the service uses to stop cleanly
// on SIGTERM: wait for in-flight work with a bound.
package shutdown

import (
	"time"
)

// WaitOrTimeout waits until done is closed or d has passed. It reports
// whether done was closed in time.
func WaitOrTimeout(done <-chan struct{}, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}
