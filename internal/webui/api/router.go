package api

import "net/http"

// NewMux builds the HTTP mux with all routes registered.
func (app *App) NewMux() *http.ServeMux {
	mux := http.NewServeMux()
	// Routes that change state go through the rate limit (see SetRateLimiter).
	// Those that make the server send or fetch something (a Telegram retry,
	// an invite email, a hub to scrape every hour) also share a per-route
	// budget across clients.
	mutate := func(pattern string, h http.HandlerFunc) { mux.Handle(pattern, app.mutating("", h)) }
	outbound := func(pattern string, h http.HandlerFunc) { mux.Handle(pattern, app.mutating(pattern, h)) }

	// Health check
	mux.HandleFunc("GET /healthz", app.handleHealthz)

	// Events API
	mux.HandleFunc("GET /api/events", app.handleListEvents)
	mux.HandleFunc("GET /api/events/{id}", app.handleGetEvent)
	outbound("POST /api/events/{id}/retrigger", app.handleRetrigger)
	outbound("PATCH /api/events/{id}/purchased", app.handleSetPurchased)
	mutate("DELETE /api/events/{id}", app.handleDeleteEvent)

	// Notifications API
	mux.HandleFunc("GET /api/notifications", app.handleListNotifications)

	// Scraper run log, and its health for Prometheus
	mux.HandleFunc("GET /api/runs", app.handleListRuns)
	mux.HandleFunc("GET /metrics", app.handleMetrics)

	// Watch list: the hub pages the scraper tracks
	mux.HandleFunc("GET /api/watches", app.handleListWatches)
	outbound("POST /api/watches", app.handleAddWatch)
	mutate("PATCH /api/watches/{slug}", app.handleUpdateWatch)

	// Dashboard: the catch-all; the patterns above are more specific and win.
	if app.static != nil {
		mux.Handle("GET /", app.static)
	}

	return mux
}
