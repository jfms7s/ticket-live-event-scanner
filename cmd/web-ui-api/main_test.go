package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jfms7s/ticket-live-event-scanner/internal/event"
	"github.com/jfms7s/ticket-live-event-scanner/internal/notifier/channels"
	"github.com/jfms7s/ticket-live-event-scanner/internal/outbox"
	"github.com/jfms7s/ticket-live-event-scanner/internal/runs"
	"github.com/jfms7s/ticket-live-event-scanner/internal/store"
	"github.com/jfms7s/ticket-live-event-scanner/internal/watch"
	"github.com/jfms7s/ticket-live-event-scanner/internal/webui/api"
	"github.com/jfms7s/ticket-live-event-scanner/internal/webui/config"
)

const waitFor = 10 * time.Second

// hermetic keeps a test off the network: any outbound HTTP the code under
// test attempts goes to a closed local port and fails at once. Requests to
// 127.0.0.1 bypass proxies, so the tests' own server is unaffected.
// TestMain points the proxy variables at a closed port before any test
// runs. net/http reads them once per process, so setting them here, ahead
// of the first request, makes any request that is not to localhost fail
// at once instead of reaching ticketline.pt, Telegram or SMTP.
func TestMain(m *testing.M) {
	for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
		os.Setenv(k, "http://127.0.0.1:1")
	}
	for _, k := range []string{"NO_PROXY", "no_proxy"} {
		os.Unsetenv(k)
	}
	os.Exit(m.Run())
}

func hermetic(t *testing.T) {
	t.Helper()
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	t.Setenv("SCRAPER_ENABLED", "false")
	t.Setenv("DIGEST_ENABLED", "false")
}

func openDB(t *testing.T) *sql.DB {
	t.Helper()
	return openAt(t, filepath.Join(t.TempDir(), "test.db"))
}

func openAt(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := store.Open(context.Background(), store.Options{Path: path, AllowEmpty: true})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// logBuffer is a bytes.Buffer safe to read while background goroutines log.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func captureLog(t *testing.T) *logBuffer {
	t.Helper()
	buf := &logBuffer{}
	log.SetOutput(buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return buf
}

func testChannels() channels.Channels {
	return channels.Channels{Enabled: map[string]bool{}}
}

func testOptions(t *testing.T) options {
	t.Helper()
	dir := t.TempDir()
	return options{
		cfg: config.Config{
			DatabasePath:       filepath.Join(dir, "run.db"),
			DatabaseAllowEmpty: true,
			BackupDir:          filepath.Join(dir, "backups"),
			ListenAddr:         "127.0.0.1:0",
		},
		channels: testChannels,
		stop:     func() <-chan struct{} { return make(chan struct{}) },
	}
}

func recvErr(t *testing.T, ch <-chan error) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(waitFor):
		t.Fatal("timed out waiting for run to return")
		return nil
	}
}

func TestRunServesAndShutsDown(t *testing.T) {
	hermetic(t)
	o := testOptions(t)
	addrCh := make(chan net.Addr, 1)
	stop := make(chan struct{})
	o.onListen = func(a net.Addr) { addrCh <- a }
	o.stop = func() <-chan struct{} { return stop }

	result := make(chan error, 1)
	go func() { result <- run(context.Background(), o) }()

	var base string
	select {
	case a := <-addrCh:
		base = "http://" + a.String()
	case err := <-result:
		t.Fatalf("run returned early: %v", err)
	case <-time.After(waitFor):
		t.Fatal("server did not start")
	}

	tests := []struct {
		method, path string
		status       int
	}{
		{http.MethodGet, "/healthz", http.StatusOK},
		{http.MethodGet, "/api/events", http.StatusOK},
		{http.MethodGet, "/metrics", http.StatusOK},
		// The embedded dashboard is 200 once built and 404 before; never a 5xx.
		{http.MethodGet, "/", 0},
		{http.MethodPost, "/api/events", http.StatusForbidden},
	}
	client := &http.Client{Timeout: waitFor}
	for _, tt := range tests {
		req, err := http.NewRequest(tt.method, base+tt.path, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", tt.method, tt.path, err)
		}
		resp.Body.Close()
		if !statusMatches(resp.StatusCode, tt.status) {
			t.Errorf("%s %s = %d, want %d", tt.method, tt.path, resp.StatusCode, tt.status)
		}
	}

	close(stop)
	if err := recvErr(t, result); err != nil {
		t.Fatalf("run after stop = %v, want nil", err)
	}
}

// statusMatches reports whether got is want, or, when want is 0, not a 5xx.
func statusMatches(got, want int) bool {
	if want == 0 {
		return got < http.StatusInternalServerError
	}
	return got == want
}

func TestRunFailures(t *testing.T) {
	hermetic(t)
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()

	tests := []struct {
		name   string
		mutate func(*options)
		want   string
	}{
		{"empty database refused", func(o *options) { o.cfg.DatabaseAllowEmpty = false }, "Failed to open the database"},
		{"port in use", func(o *options) { o.cfg.ListenAddr = taken.Addr().String() }, "Server error"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o := testOptions(t)
			tt.mutate(&o)
			err := run(context.Background(), o)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("run = %v, want error containing %q", err, tt.want)
			}
		})
	}
}

// schedulersOn turns the schedulers on with a scrape that fails before it
// makes any request: the only watch in o's database is disabled.
func schedulersOn(t *testing.T, o options) {
	t.Helper()
	t.Setenv("SCRAPER_ENABLED", "true")
	t.Setenv("DIGEST_ENABLED", "true")
	t.Setenv("TICKETLINE_HUB_PAGES", testHub)
	db := openAt(t, o.cfg.DatabasePath)
	disableWatch(t, db, testHub)
	db.Close()
}

// pendingSend queues one Telegram notification in o's database and has o
// send it with send.
func pendingSend(t *testing.T, o *options, send func(context.Context, event.Discovered) (string, error)) {
	t.Helper()
	db := openAt(t, o.cfg.DatabasePath)
	queued, err := (&outbox.Queue{DB: db}).EnqueueDiscovered(context.Background(), &event.Discovered{EventID: 1, Title: "Show"})
	if err != nil || !queued {
		t.Fatalf("enqueue = %v, %v", queued, err)
	}
	db.Close()
	o.channels = func() channels.Channels {
		c := testChannels()
		c.Senders.Telegram = send
		return c
	}
}

func TestRunBindFailureStartsNoBackgroundWork(t *testing.T) {
	hermetic(t)
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()

	o := testOptions(t)
	o.cfg.ListenAddr = taken.Addr().String()
	schedulersOn(t, o)
	var sends atomic.Int32
	pendingSend(t, &o, func(context.Context, event.Discovered) (string, error) {
		sends.Add(1)
		return "id", nil
	})
	logs := captureLog(t)

	if err := run(context.Background(), o); err == nil || !strings.Contains(err.Error(), "Server error") {
		t.Fatalf("run = %v, want a Server error", err)
	}

	if _, err := os.Stat(o.cfg.BackupDir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("stat backup dir = %v, want it not to exist", err)
	}
	for _, job := range []string{"scrape:", "digest:", "backup:"} {
		if strings.Contains(logs.String(), job) {
			t.Errorf("%s was started; log %q", job, logs.String())
		}
	}
	if n := sends.Load(); n != 0 {
		t.Errorf("%d notifications sent, want 0", n)
	}
	sum, err := runs.NewReader(runs.SQLStore{DB: openAt(t, o.cfg.DatabasePath)}).Summary(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(sum.Latest) != 0 {
		t.Errorf("runs recorded: %v, want none", sum.Latest)
	}
}

func TestRunStartupJobsRunOnce(t *testing.T) {
	hermetic(t)
	o := testOptions(t)
	schedulersOn(t, o)
	// Stop at once: shutdown still waits for the start-up runs.
	stop := make(chan struct{})
	close(stop)
	o.stop = func() <-chan struct{} { return stop }
	logs := captureLog(t)

	if err := run(context.Background(), o); err != nil {
		t.Fatalf("run = %v, want nil", err)
	}

	for _, job := range []string{"scrape", "digest", "backup"} {
		if n := strings.Count(logs.String(), job+": running"); n != 1 {
			t.Errorf("%s ran %d times at start-up, want 1; log %q", job, n, logs.String())
		}
	}
}

// brokenListener fails its Accept once broken is closed.
type brokenListener struct {
	net.Listener
	broken <-chan struct{}
}

func (l brokenListener) Accept() (net.Conn, error) {
	<-l.broken
	return nil, errors.New("accept broke")
}

func TestRunStopSignalEndsWaitAfterServeFailure(t *testing.T) {
	hermetic(t)
	o := testOptions(t)
	// A send that ignores its cancellation keeps the background work busy.
	sending, cancelled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { close(release) })
	pendingSend(t, &o, func(ctx context.Context, _ event.Discovered) (string, error) {
		close(sending)
		<-ctx.Done()
		close(cancelled)
		<-release
		return "", ctx.Err()
	})
	o.listen = func(network, address string) (net.Listener, error) {
		ln, err := net.Listen(network, address)
		return brokenListener{ln, sending}, err
	}
	stop := make(chan struct{})
	o.stop = func() <-chan struct{} { return stop }

	result := make(chan error, 1)
	go func() { result <- run(context.Background(), o) }()

	// The send is cancelled only once run is giving up on the server.
	select {
	case <-cancelled:
	case <-time.After(waitFor):
		t.Fatal("the send was not cancelled")
	}
	close(stop)
	// waitFor is shorter than backgroundStopTimeout.
	if err := recvErr(t, result); err == nil || !strings.Contains(err.Error(), "accept broke") {
		t.Fatalf("run = %v, want the serve error", err)
	}
}

func TestManualRun(t *testing.T) {
	hermetic(t)
	tests := []struct {
		name       string
		env        map[string]string
		scrape     bool
		digest     bool
		sender     func(context.Context, string) (string, error)
		disableHub bool
		wantError  string
	}{
		// The only hub is seeded and then disabled, so the scrape fails
		// before any request is made.
		{name: "scrape with every watch disabled", scrape: true, env: map[string]string{"TICKETLINE_HUB_PAGES": testHub}, disableHub: true, wantError: "Scrape failed: no enabled watch"},
		{name: "bad scraper config", scrape: true, env: map[string]string{"REQUEST_DELAY_MS": "soon"}, wantError: "Scraper configuration"},
		{name: "digest without sender", digest: true},
		{name: "digest with sender", digest: true, sender: func(context.Context, string) (string, error) { return "id", nil }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			ch := testChannels()
			ch.Digest = tt.sender
			o := options{scrapeOnce: tt.scrape, digestOnce: tt.digest}
			db := openDB(t)
			if tt.disableHub {
				disableWatch(t, db, testHub)
			}
			err := manualRun(context.Background(), db, ch, o)
			checkError(t, err, tt.wantError)
		})
	}
}

// testHub is a hub slug for tests that must never be fetched.
const testHub = "test-hub-1"

// disableWatch adds slug as a watch and disables it.
func disableWatch(t *testing.T, db *sql.DB, slug string) {
	t.Helper()
	ctx := context.Background()
	if _, err := watch.Add(ctx, db, slug, "", time.Now(), 10); err != nil {
		t.Fatalf("add watch: %v", err)
	}
	off := false
	if _, err := watch.Update(ctx, db, slug, &off, nil, 10); err != nil {
		t.Fatalf("disable watch: %v", err)
	}
}

func checkError(t *testing.T, err error, want string) {
	t.Helper()
	switch {
	case want == "" && err != nil:
		t.Fatalf("unexpected error: %v", err)
	case want != "" && (err == nil || !strings.Contains(err.Error(), want)):
		t.Fatalf("error = %v, want one containing %q", err, want)
	}
}

func TestBuildHandlerCORS(t *testing.T) {
	tests := []struct {
		name       string
		origin     string
		wantStatus int
		wantHeader string
		wantLog    string
	}{
		{"no CORS", "", http.StatusMethodNotAllowed, "", "TRUSTED_PROXY_CIDRS is empty"},
		{"specific origin", "https://dash.example", http.StatusOK, "https://dash.example", ""},
		{"wildcard origin", "*", http.StatusOK, "*", "CORS_ORIGIN=*"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logs := captureLog(t)
			app := api.NewApp(openDB(t), func() {})
			h := buildHandler(app, config.Config{CORSOrigin: tt.origin})

			req := httptest.NewRequest(http.MethodOptions, "/api/events", nil)
			req.Header.Set("Origin", "https://dash.example")
			req.Header.Set("Access-Control-Request-Method", "POST")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			if rec.Code != tt.wantStatus {
				t.Errorf("preflight status = %d, want %d", rec.Code, tt.wantStatus)
			}
			if got := rec.Header().Get("Access-Control-Allow-Origin"); got != tt.wantHeader {
				t.Errorf("Allow-Origin = %q, want %q", got, tt.wantHeader)
			}
			if !strings.Contains(logs.String(), tt.wantLog) {
				t.Errorf("log %q lacks %q", logs.String(), tt.wantLog)
			}
		})
	}
}

// slowServer returns a started server whose handler blocks until release is
// closed, and a request in flight against it.
func slowServer(t *testing.T) (server *http.Server, release func()) {
	t.Helper()
	block := make(chan struct{})
	entered := make(chan struct{})
	server = &http.Server{
		Addr: "127.0.0.1:0",
		Handler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			close(entered)
			<-block
		}),
	}
	ln, err := listen(server.Addr, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	startServer(server, ln, make(chan error, 1))
	go func() {
		if resp, err := http.Get("http://" + ln.Addr().String()); err == nil {
			resp.Body.Close()
		}
	}()
	<-entered
	return server, func() { close(block) }
}

func TestShutdownAll(t *testing.T) {
	t.Run("everything stops in time", func(t *testing.T) {
		logs := captureLog(t)
		bg := make(chan struct{})
		close(bg)
		cancelled := false
		shutdownAll(&http.Server{}, func() { cancelled = true }, bg, time.Second, time.Second)
		if !cancelled || !strings.Contains(logs.String(), "Stopped; closing the database") {
			t.Errorf("cancelled=%v log=%q", cancelled, logs.String())
		}
	})
	t.Run("http and background time out", func(t *testing.T) {
		logs := captureLog(t)
		server, release := slowServer(t)
		defer release()
		cancelled := false
		shutdownAll(server, func() { cancelled = true }, make(chan struct{}), 20*time.Millisecond, 20*time.Millisecond)
		out := logs.String()
		if !cancelled || !strings.Contains(out, "Server shutdown error") || !strings.Contains(out, "Still busy after") {
			t.Errorf("cancelled=%v log=%q", cancelled, out)
		}
	})
}

func TestListenAndStartServer(t *testing.T) {
	t.Run("bind error", func(t *testing.T) {
		taken, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer taken.Close()
		_, err = listen(taken.Addr().String(), nil, nil)
		if err == nil || !strings.Contains(err.Error(), "Server error") {
			t.Fatalf("listen = %v, want a Server error", err)
		}
	})
	t.Run("closing the server is not an error", func(t *testing.T) {
		serverErr := make(chan error, 1)
		server := &http.Server{Addr: "127.0.0.1:0"}
		ln, err := listen(server.Addr, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		startServer(server, ln, serverErr)
		server.Close()
		select {
		case err := <-serverErr:
			t.Fatalf("closing the server reported %v", err)
		case <-time.After(50 * time.Millisecond):
		}
	})
}

func TestAbort(t *testing.T) {
	captureLog(t)
	cancelled := false
	bg := make(chan struct{})
	close(bg)
	want := errors.New("boom")
	if got := abort(func() { cancelled = true }, bg, nil, want); got != want || !cancelled {
		t.Fatalf("abort = %v cancelled=%v", got, cancelled)
	}
}

func TestAllDone(t *testing.T) {
	a, b := make(chan struct{}), make(chan struct{})
	done := allDone(a, b)
	close(a)
	select {
	case <-done:
		t.Fatal("allDone closed before every channel")
	case <-time.After(20 * time.Millisecond):
	}
	close(b)
	select {
	case <-done:
	case <-time.After(waitFor):
		t.Fatal("allDone did not close")
	}
}

func TestEnvOff(t *testing.T) {
	tests := map[string]bool{"": false, "true": false, "yes": false, "false": true, "FALSE": true, "0": true}
	for value, want := range tests {
		t.Setenv("TEST_ENV_OFF", value)
		if got := envOff("TEST_ENV_OFF"); got != want {
			t.Errorf("envOff(%q) = %v, want %v", value, got, want)
		}
	}
}

// recentRun records one finished run in db.
func recentRun(t *testing.T, db *sql.DB, finished time.Time) {
	t.Helper()
	start := finished.Add(-time.Minute)
	rec := runs.Record{RunID: runs.RunID(start), HubID: 1, HubSlug: "hub", StartedAt: start, FinishedAt: finished}
	if err := runs.Write(context.Background(), runs.SQLStore{DB: db}, []runs.Record{rec}); err != nil {
		t.Fatal(err)
	}
}

func TestRanRecently(t *testing.T) {
	ctx := context.Background()
	reader := func(db *sql.DB) *runs.Reader { return runs.NewReader(runs.SQLStore{DB: db}) }

	t.Run("empty log", func(t *testing.T) {
		if ranRecently(ctx, reader(openDB(t)), time.Hour) {
			t.Error("empty log counted as a recent run")
		}
	})
	t.Run("recent and old runs", func(t *testing.T) {
		db := openDB(t)
		recentRun(t, db, time.Now().Add(-2*time.Hour))
		if ranRecently(ctx, reader(db), time.Hour) {
			t.Error("a two-hour-old run counted as recent")
		}
		recentRun(t, db, time.Now().Add(-time.Minute))
		if !ranRecently(ctx, reader(db), time.Hour) {
			t.Error("a one-minute-old run did not count as recent")
		}
	})
	t.Run("closed database", func(t *testing.T) {
		db := openDB(t)
		r := reader(db)
		db.Close()
		if ranRecently(ctx, r, time.Hour) {
			t.Error("an unreadable log counted as a recent run")
		}
	})
}

func TestStartSchedulers(t *testing.T) {
	tests := []struct {
		name    string
		env     map[string]string
		wantLog string
	}{
		{"scraper off", map[string]string{"SCRAPER_ENABLED": "false"}, "schedulers are OFF"},
		{"bad scraper config", map[string]string{"SCRAPER_ENABLED": "true", "REQUEST_DELAY_MS": "soon"}, "DISABLED"},
		{"scrape only", map[string]string{"SCRAPER_ENABLED": "true", "DIGEST_ENABLED": "false"}, "Digest scheduler is OFF"},
		{"scrape and digest", map[string]string{"SCRAPER_ENABLED": "true", "DIGEST_ENABLED": "true"}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hermetic(t)
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			logs := captureLog(t)
			db := openDB(t)
			// A run just finished, so the start-up scrape is skipped; with
			// no Telegram sender the start-up digest check does nothing.
			recentRun(t, db, time.Now())
			ctx, cancel := context.WithCancel(context.Background())
			done := startSchedulers(ctx, db, &outbox.Queue{DB: db}, nil, runs.NewReader(runs.SQLStore{DB: db}))
			cancel()
			select {
			case <-done:
			case <-time.After(waitFor):
				t.Fatal("schedulers did not stop after cancel")
			}
			if !strings.Contains(logs.String(), tt.wantLog) {
				t.Errorf("log %q lacks %q", logs.String(), tt.wantLog)
			}
		})
	}
}
