// Package main runs the web-ui-api service, a long-lived Kubernetes Deployment.
//
// Responsibilities:
//  1. Send the notifications the outbox holds (package deliver): the
//     Telegram message for each new session and the calendar-invite email,
//     with retries. A channel whose configuration is incomplete is disabled
//     (see ticket_scanner_notifier_enabled).
//  2. Run the scraper every hour and the weekly digest on Sunday evening
//     (package schedule); `--scrape-once` and `--digest-once` run one by
//     hand and exit.
//  3. Serve an HTTP API to query events and notifications and to trigger
//     retries, plus the scraper's run log (GET /api/runs), and the dashboard
//     (the embedded web/frontend build) on the same origin.
//
// Everything is in one process on one SQLite file; there is no message
// broker.
package main

import (
	"context"
	"database/sql"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"
	// The image has no zone database; the digest runs on Lisbon time.
	_ "time/tzdata"

	"github.com/jfms7s/ticket-live-event-scanner/internal/backup"
	"github.com/jfms7s/ticket-live-event-scanner/internal/deliver"
	"github.com/jfms7s/ticket-live-event-scanner/internal/notifier/channels"
	"github.com/jfms7s/ticket-live-event-scanner/internal/outbox"
	"github.com/jfms7s/ticket-live-event-scanner/internal/runs"
	"github.com/jfms7s/ticket-live-event-scanner/internal/schedule"
	scraperconfig "github.com/jfms7s/ticket-live-event-scanner/internal/scraper/config"
	"github.com/jfms7s/ticket-live-event-scanner/internal/scraper/job"
	"github.com/jfms7s/ticket-live-event-scanner/internal/shutdown"
	"github.com/jfms7s/ticket-live-event-scanner/internal/store"
	"github.com/jfms7s/ticket-live-event-scanner/internal/webui/api"
	"github.com/jfms7s/ticket-live-event-scanner/internal/webui/config"
	"github.com/jfms7s/ticket-live-event-scanner/internal/webui/static"
	"github.com/jfms7s/ticket-live-event-scanner/web/frontend"
)

// backgroundStopTimeout bounds how long shutdown waits for the delivery
// poller and the scheduled jobs to finish what they are doing, inside
// Kubernetes' 30 s grace period (the HTTP server gets 10 s before it).
const backgroundStopTimeout = 15 * time.Second

func main() {
	scrapeOnce := flag.Bool("scrape-once", false, "run one discovery now and exit (a manual scrape: kubectl exec ... --scrape-once)")
	digestOnce := flag.Bool("digest-once", false, "post this week's digest now and exit (it takes the week's slot: Sunday's scheduled digest is then not sent again)")
	flag.Parse()

	cfg := config.Load()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Open the SQLite database and migrate the schema. An empty one is
	// refused unless DATABASE_ALLOW_EMPTY: a wrong or unmounted volume must
	// not look like a fresh install (every session would be announced again).
	db, err := store.Open(ctx, store.Options{
		Path:       cfg.DatabasePath,
		AllowEmpty: cfg.DatabaseAllowEmpty,
	})
	if err != nil {
		log.Fatalf("Failed to open the database: %v", err)
	}
	defer db.Close()

	ch := channels.FromEnv()
	runLog := runs.SQLStore{DB: db}

	// A manual run: do the job on this process's database and exit, without
	// serving or sending. What a scrape queues is sent by the running
	// server's poller within seconds.
	if *scrapeOnce || *digestOnce {
		scfg, err := scraperconfig.Load()
		if err != nil {
			log.Fatalf("Scraper configuration: %v", err)
		}
		deps := job.Deps{Config: scfg, DB: db, Queue: &outbox.Queue{DB: db}, SendDigest: ch.Digest}
		if *scrapeOnce {
			if err := job.Scrape(ctx, deps); err != nil {
				log.Fatalf("Scrape failed: %v", err)
			}
		}
		if *digestOnce {
			if err := job.Digest(ctx, deps); err != nil {
				log.Fatalf("Digest failed: %v", err)
			}
		}
		return
	}

	// The delivery poller sends what the outbox holds.
	poller := deliver.New(db, ch.Senders, ch.TelegramGap)
	var background sync.WaitGroup
	background.Add(1)
	go func() {
		defer background.Done()
		poller.Run(ctx)
	}()

	// The scraper and the weekly digest, formerly two CronJobs.
	queue := &outbox.Queue{DB: db, Nudge: poller.Nudge}
	schedulersDone := startSchedulers(ctx, db, queue, ch.Digest, runs.NewReader(runLog))
	// The daily database backup, when BACKUP_DIR is set.
	backupDone, backups := backup.Start(ctx, db, cfg.BackupDir, cfg.DatabasePath)

	// Setup HTTP server
	app := api.NewApp(db, poller.Nudge)
	if backups != nil {
		app.SetBackups(backups)
	}
	app.SetNotifierStatus(ch.Enabled)
	app.SetRuns(runs.NewReader(runLog))
	// No authentication yet: keep any one client from flooding the routes
	// that send messages and emails or add scrape load.
	app.SetRateLimiter(api.NewRateLimiter(cfg.TrustedProxies))
	if len(cfg.TrustedProxies) == 0 {
		log.Println("WARNING: TRUSTED_PROXY_CIDRS is empty, so the rate limit keys clients by the connection's peer: behind a proxy or ingress all clients share one budget; set it to the proxy's range (e.g. the k3s pod range 10.42.0.0/16)")
	}
	if cfg.CORSOrigin == "*" {
		log.Println("WARNING: CORS_ORIGIN=* lets any website call mutating endpoints; set it to the dashboard origin")
	}
	app.SetStatic(static.Handler(frontend.Dist()))
	handler := api.RequireCustomHeader(app.NewMux())
	if cfg.CORSOrigin != "" {
		// Only for a dev setup serving the dashboard from another origin;
		// in production it shares this one. Outermost, so preflights are
		// answered before the header check.
		handler = api.CORSMiddleware(handler, cfg.CORSOrigin)
	}

	// Timeouts keep a slow or idle client from holding connections open
	// on a small pod.
	server := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	// Start server in a goroutine
	go func() {
		log.Printf("Starting HTTP server on %s", cfg.ListenAddr)
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("Server error: %v", err)
		}
	}()

	// Wait for shutdown signal
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)
	<-sigChan

	// Order matters: stop HTTP, stop the poller and the jobs and wait for
	// the work in hand, and only then let the deferred db.Close run. Both
	// waits stay inside Kubernetes' 30 s grace period.
	log.Println("Shutting down: stopping the HTTP server...")
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutdownCancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		log.Printf("Server shutdown error: %v", err)
	}

	log.Println("Shutting down: stopping the poller and the scheduled jobs...")
	cancel()
	pollerDone := make(chan struct{})
	go func() {
		background.Wait()
		close(pollerDone)
	}()
	if shutdown.WaitOrTimeout(allDone(pollerDone, schedulersDone, backupDone), backgroundStopTimeout) {
		log.Println("Stopped; closing the database")
	} else {
		log.Printf("Still busy after %v; closing the database anyway", backgroundStopTimeout)
	}
}

// allDone returns a channel that is closed once every channel in chans is.
func allDone(chans ...<-chan struct{}) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		for _, c := range chans {
			<-c
		}
		close(done)
	}()
	return done
}

// startSchedulers runs discovery every hour on the hour and the digest on
// Sunday at 19:00 Lisbon time (caught up at the next start or hour until
// Monday 19:00 if that was missed), in the background until ctx is cancelled. The
// returned channel is closed once both have returned. SCRAPER_ENABLED=false
// turns both off (a dev setup that only wants the dashboard) and
// DIGEST_ENABLED=false turns off the digest alone; a malformed
// scraper setting disables them with a logged error rather than stopping
// the dashboard.
func startSchedulers(ctx context.Context, db *sql.DB, queue *outbox.Queue, sendDigest func(context.Context, string) (string, error), reader *runs.Reader) <-chan struct{} {
	done := make(chan struct{})
	if envOff("SCRAPER_ENABLED") {
		log.Printf("Scraper and digest schedulers are OFF (SCRAPER_ENABLED=%s)", os.Getenv("SCRAPER_ENABLED"))
		close(done)
		return done
	}
	digestOn := !envOff("DIGEST_ENABLED")
	if !digestOn {
		log.Printf("Digest scheduler is OFF (DIGEST_ENABLED=%s)", os.Getenv("DIGEST_ENABLED"))
	}
	scfg, err := scraperconfig.Load()
	if err != nil {
		log.Printf("ERROR the scraper and digest are DISABLED: %v", err)
		close(done)
		return done
	}
	deps := job.Deps{Config: scfg, DB: db, Queue: queue, SendDigest: sendDigest}

	// Scrape at start-up, as a CronJob would at its next hour at the latest,
	// unless a run finished a moment ago: a pod stuck restarting must not
	// hit ticketline.pt on every start.
	atStart := !ranRecently(ctx, reader, startupGap)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		schedule.Run(ctx, schedule.System{}, schedule.Job{
			Name: "scrape", Timeout: job.ScrapeTimeout,
			Run: func(ctx context.Context) error { return job.Scrape(ctx, deps) },
		}, schedule.Hourly(), atStart)
	}()
	if digestOn {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// At start-up and at the top of every hour, the digest is sent if
			// one is due (from Sunday 19:00 Lisbon to Monday 19:00 unless it
			// is sent; see digest.SendIfDue), so a Sunday missed while the
			// pod was down or restarting is caught up. The hour tick at 19:00
			// is Sunday's scheduled send. This one goroutine is the only
			// in-process sender, so two checks never race.
			schedule.Run(ctx, schedule.System{}, schedule.Job{
				Name: "digest", Timeout: 5 * time.Minute,
				// Retry a failure a few times now; the next tick tries again.
				// The week is claimed before each post: a retry after a post
				// Telegram refused claims it again, and one after an unknown
				// outcome finds it claimed and posts nothing.
				Run: func(ctx context.Context) error {
					return schedule.Retry(ctx, schedule.System{}, 3, 30*time.Second, func(ctx context.Context) error { return job.DigestIfDue(ctx, deps) })
				},
			}, schedule.Hourly(), true)
		}()
	}
	go func() {
		wg.Wait()
		close(done)
	}()
	return done
}

// envOff reports whether the environment variable name is set to "false"
// or "0" (any case); unset or any other value means on.
func envOff(name string) bool {
	v := strings.ToLower(os.Getenv(name))
	return v == "false" || v == "0"
}

// startupGap is how recently a run must have finished for start-up to skip
// its own scrape.
const startupGap = 10 * time.Minute

// ranRecently reports whether the run log has a run that finished within d.
// An unreadable log counts as "no".
func ranRecently(ctx context.Context, reader *runs.Reader, d time.Duration) bool {
	sum, err := reader.Summary(ctx, 0)
	if err != nil {
		return false
	}
	for _, h := range sum.Latest {
		if time.Since(h.FinishedAt) < d {
			return true
		}
	}
	return false
}
