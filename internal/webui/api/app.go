// Package api implements the HTTP API served by web-ui-api for the
// dashboard to query events and notifications, and to trigger retries.
package api

import (
	"context"
	"database/sql"
	"net/http"
	"time"

	"github.com/jfms7s/ticket-live-event-scanner/internal/outbox"
	"github.com/jfms7s/ticket-live-event-scanner/internal/runs"
)

// RunsReader reads the scraper's run log (see package runs).
type RunsReader interface {
	Summary(ctx context.Context, limit int) (runs.Summary, error)
}

// Backups says when the newest database backup was taken (see package
// backup); false when there is none.
type Backups interface {
	Latest() (time.Time, bool)
}

// App holds dependencies for HTTP handlers.
type App struct {
	db *sql.DB
	// queue takes the notifications the API causes: a retry, an invite.
	queue *outbox.Queue
	runs  RunsReader

	static http.Handler
	// notifiers says which delivery channels are enabled; see SetNotifierStatus.
	notifiers map[string]bool
	// limiter limits the mutating routes; see SetRateLimiter.
	limiter *RateLimiter
	// backups reports the newest database backup; see SetBackups.
	backups Backups
}

// NewApp constructs an App over the database. nudge, when set, is called
// after a notification is queued so the poller sends it now.
func NewApp(db *sql.DB, nudge func()) *App {
	return &App{db: db, queue: &outbox.Queue{DB: db, Nudge: nudge}}
}

// SetRuns sets the run log GET /api/runs reads. Without one the endpoint
// answers with no runs.
func (app *App) SetRuns(r RunsReader) { app.runs = r }

// SetStatic sets the handler for every GET path the API does not claim, which
// is how the dashboard is served from the same origin. Without one those
// paths answer 404.
func (app *App) SetStatic(h http.Handler) { app.static = h }

// SetNotifierStatus sets which delivery channels ("telegram", "email") are
// enabled, for /metrics. A channel with incomplete configuration is
// disabled rather than stopping the process, so its absence must be visible.
func (app *App) SetNotifierStatus(enabled map[string]bool) { app.notifiers = enabled }

// SetBackups sets where /metrics reads the newest database backup's time.
// Without one (backups off) the series is absent.
func (app *App) SetBackups(b Backups) { app.backups = b }

// SetRateLimiter sets the limiter for the mutating routes (POST, PATCH,
// DELETE); reads are never limited. Call it before NewMux. Without one the
// mutating routes are not limited.
func (app *App) SetRateLimiter(l *RateLimiter) { app.limiter = l }

// mutating wraps the handler of a mutating route with the rate limit, if
// one is set. route names the per-route budget shared by every client, or
// is empty for none (see RateLimiter.Limit).
func (app *App) mutating(route string, h http.HandlerFunc) http.Handler {
	if app.limiter == nil {
		return h
	}
	return app.limiter.Limit(route, h)
}
