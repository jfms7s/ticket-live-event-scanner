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
	"fmt"
	"log"
	"net"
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

// httpStopTimeout bounds how long shutdown waits for in-flight HTTP requests.
const httpStopTimeout = 10 * time.Second

// options are what run needs from its caller: the parsed flags, the loaded
// configuration, and the pieces a test replaces (the delivery channels, the
// shutdown trigger).
type options struct {
	scrapeOnce bool
	digestOnce bool
	cfg        config.Config
	// channels builds the delivery channels; it is called once the database
	// is open (channels.FromEnv in production).
	channels func() channels.Channels
	// stop is called once the server is up and returns the channel whose
	// closing starts the shutdown (SIGINT or SIGTERM in production).
	stop func() <-chan struct{}
	// listen, when set, replaces net.Listen.
	listen func(network, address string) (net.Listener, error)
	// onListen, when set, is told the address the server listens on.
	onListen func(net.Addr)
}

func main() {
	scrapeOnce := flag.Bool("scrape-once", false, "run one discovery now and exit (a manual scrape: kubectl exec ... --scrape-once)")
	digestOnce := flag.Bool("digest-once", false, "post this week's digest now and exit (it takes the week's slot: Sunday's scheduled digest is then not sent again)")
	flag.Parse()

	err := run(context.Background(), options{
		scrapeOnce: *scrapeOnce,
		digestOnce: *digestOnce,
		cfg:        config.Load(),
		channels:   channels.FromEnv,
		stop:       signalStop,
	})
	if err != nil {
		log.Fatalf("%v", err)
	}
}

// signalStop returns a channel that is closed on the first SIGINT or SIGTERM.
func signalStop() <-chan struct{} {
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)
	stop := make(chan struct{})
	go func() {
		<-sigChan
		close(stop)
	}()
	return stop
}

// run opens the database and then either does the manual run the flags ask
// for or serves until o.stop fires, shutting down in order. The returned
// error is fatal: main logs it and exits non-zero.
func run(ctx context.Context, o options) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Open the SQLite database and migrate the schema. An empty one is
	// refused unless DATABASE_ALLOW_EMPTY: a wrong or unmounted volume must
	// not look like a fresh install (every session would be announced again).
	db, err := store.Open(ctx, store.Options{
		Path:       o.cfg.DatabasePath,
		AllowEmpty: o.cfg.DatabaseAllowEmpty,
	})
	if err != nil {
		return fmt.Errorf("Failed to open the database: %w", err)
	}
	defer db.Close()

	ch := o.channels()
	if o.scrapeOnce || o.digestOnce {
		return manualRun(ctx, db, ch, o)
	}
	return serve(ctx, cancel, db, ch, o)
}

// manualRun does the job the flags ask for on this process's database and
// returns, without serving or sending. What a scrape queues is sent by the
// running server's poller within seconds.
func manualRun(ctx context.Context, db *sql.DB, ch channels.Channels, o options) error {
	scfg, err := scraperconfig.Load()
	if err != nil {
		return fmt.Errorf("Scraper configuration: %w", err)
	}
	deps := job.Deps{Config: scfg, DB: db, Queue: &outbox.Queue{DB: db}, SendDigest: ch.Digest}
	if o.scrapeOnce {
		if err := job.Scrape(ctx, deps); err != nil {
			return fmt.Errorf("Scrape failed: %w", err)
		}
	}
	if o.digestOnce {
		if err := job.Digest(ctx, deps); err != nil {
			return fmt.Errorf("Digest failed: %w", err)
		}
	}
	return nil
}

// serve binds the server's address, starts the delivery poller, the
// schedulers, the backup and the HTTP server, waits for o.stop, and shuts them
// down. cancel stops the poller and the jobs.
func serve(ctx context.Context, cancel context.CancelFunc, db *sql.DB, ch channels.Channels, o options) error {
	cfg := o.cfg
	runLog := runs.SQLStore{DB: db}

	// Bind before starting any background work: a process that cannot listen
	// must not scrape, post the digest, send or back up on its way out.
	// Connections made from here on wait until the server is serving.
	ln, err := listen(cfg.ListenAddr, o.listen, o.onListen)
	if err != nil {
		return err
	}

	// The delivery poller sends what the outbox holds.
	poller := deliver.New(db, ch.Senders, ch.TelegramGap)
	pollerDone := make(chan struct{})
	go func() {
		defer close(pollerDone)
		poller.Run(ctx)
	}()

	queue := &outbox.Queue{DB: db, Nudge: poller.Nudge}
	schedulersDone := startSchedulers(ctx, db, queue, ch.Digest, runs.NewReader(runLog))
	// The daily database backup, when BACKUP_DIR is set.
	backupDone, backups := backup.Start(ctx, db, cfg.BackupDir, cfg.DatabasePath)

	app := api.NewApp(db, poller.Nudge)
	if backups != nil {
		app.SetBackups(backups)
	}
	app.SetNotifierStatus(ch.Enabled)
	app.SetRuns(runs.NewReader(runLog))
	server := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           buildHandler(app, cfg),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	background := allDone(pollerDone, schedulersDone, backupDone)
	serverErr := make(chan error, 1)
	startServer(server, ln, serverErr)
	stop := o.stop()
	select {
	case <-stop:
		shutdownAll(server, cancel, background, httpStopTimeout, backgroundStopTimeout)
		return nil
	case err := <-serverErr:
		// Drop the connections still open, so no handler runs against the
		// database after run closes it.
		server.Close()
		return abort(cancel, background, stop, err)
	}
}

// abort stops the background work after the server failed and returns err.
// Closing stop ends the wait: the signals are caught by then, so a SIGINT or
// SIGTERM would otherwise do nothing until the background work is done.
func abort(cancel context.CancelFunc, background, stop <-chan struct{}, err error) error {
	cancel()
	waited := make(chan struct{})
	go func() {
		defer close(waited)
		stopBackground(background, backgroundStopTimeout)
	}()
	select {
	case <-waited:
	case <-stop:
		log.Println("Stop signal received; closing the database without waiting for the background work")
	}
	return err
}

// buildHandler sets up the app's middleware and returns the handler the
// server serves: the dashboard and the API behind the CSRF header guard and
// the rate limit, and CORS outermost when an origin is configured.
func buildHandler(app *api.App, cfg config.Config) http.Handler {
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
	return handler
}

// listen binds address with bind (net.Listen when nil) and tells onListen,
// when set, where it listens.
func listen(address string, bind func(network, address string) (net.Listener, error), onListen func(net.Addr)) (net.Listener, error) {
	if bind == nil {
		bind = net.Listen
	}
	ln, err := bind("tcp", address)
	if err != nil {
		return nil, fmt.Errorf("Server error: %w", err)
	}
	if onListen != nil {
		onListen(ln.Addr())
	}
	return ln, nil
}

// startServer serves on ln in the background; a serve failure is sent to
// serverErr.
func startServer(server *http.Server, ln net.Listener, serverErr chan<- error) {
	go func() {
		log.Printf("Starting HTTP server on %s", server.Addr)
		if err := server.Serve(ln); err != nil && err != http.ErrServerClosed {
			serverErr <- fmt.Errorf("Server error: %w", err)
		}
	}()
}

// shutdownAll stops HTTP, stops the poller and the jobs and waits for the
// work in hand, and only then returns so the caller's deferred db.Close runs.
// Both waits stay inside Kubernetes' 30 s grace period.
func shutdownAll(server *http.Server, cancel context.CancelFunc, background <-chan struct{}, httpTimeout, bgTimeout time.Duration) {
	log.Println("Shutting down: stopping the HTTP server...")
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), httpTimeout)
	defer shutdownCancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		log.Printf("Server shutdown error: %v", err)
	}

	log.Println("Shutting down: stopping the poller and the scheduled jobs...")
	cancel()
	stopBackground(background, bgTimeout)
}

// stopBackground waits up to timeout for the background work to finish.
func stopBackground(background <-chan struct{}, timeout time.Duration) {
	if shutdown.WaitOrTimeout(background, timeout) {
		log.Println("Stopped; closing the database")
	} else {
		log.Printf("Still busy after %v; closing the database anyway", timeout)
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

	// Scrape at start-up unless a run finished a moment ago: a pod stuck
	// restarting must not hit ticketline.pt on every start.
	atStart := !ranRecently(ctx, reader, startupGap)
	jobs := []struct {
		job     schedule.Job
		atStart bool
	}{{scrapeJob(deps), atStart}}
	if digestOn {
		jobs = append(jobs, struct {
			job     schedule.Job
			atStart bool
		}{digestJob(deps), true})
	}
	var wg sync.WaitGroup
	for _, j := range jobs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			schedule.Run(ctx, schedule.System{}, j.job, schedule.Hourly(), j.atStart)
		}()
	}
	go func() {
		wg.Wait()
		close(done)
	}()
	return done
}

// scrapeJob is the hourly discovery.
func scrapeJob(deps job.Deps) schedule.Job {
	return schedule.Job{
		Name: "scrape", Timeout: job.ScrapeTimeout,
		Run: func(ctx context.Context) error { return job.Scrape(ctx, deps) },
	}
}

// digestJob checks at start-up and at the top of every hour whether the
// digest is due (from Sunday 19:00 Lisbon to Monday 19:00 unless it is sent;
// see digest.SendIfDue), so a Sunday missed while the pod was down or
// restarting is caught up. The hour tick at 19:00 is Sunday's scheduled
// send. The one goroutine running it is the only in-process sender, so two
// checks never race.
func digestJob(deps job.Deps) schedule.Job {
	return schedule.Job{
		Name: "digest", Timeout: 5 * time.Minute,
		// Retry a failure a few times now; the next tick tries again.
		// The week is claimed before each post: a retry after a post
		// Telegram refused claims it again, and one after an unknown
		// outcome finds it claimed and posts nothing.
		Run: func(ctx context.Context) error {
			return schedule.Retry(ctx, schedule.System{}, 3, 30*time.Second, func(ctx context.Context) error { return job.DigestIfDue(ctx, deps) })
		},
	}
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
