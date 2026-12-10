package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jfms7s/ticket-live-event-scanner/internal/runs"
	"github.com/jfms7s/ticket-live-event-scanner/internal/store"
)

func watchesServer(t *testing.T) (*App, *httptest.Server) {
	t.Helper()
	app := NewApp(setupTestDB(t), nil)
	srv := httptest.NewServer(RequireCustomHeader(app.NewMux()))
	t.Cleanup(srv.Close)
	return app, srv
}

func send(t *testing.T, srv *httptest.Server, method, path, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set(CustomHeader, "test")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// sendWatch sends the request, requires want and decodes the watch answered.
func sendWatch(t *testing.T, srv *httptest.Server, method, path, body string, want int) watchResponse {
	t.Helper()
	code, resp := send(t, srv, method, path, body)
	var w watchResponse
	if code != want || json.Unmarshal([]byte(resp), &w) != nil {
		t.Fatalf("%s %s = %d %s, want %d", method, path, code, resp, want)
	}
	return w
}

func TestAddListAndUpdateWatches(t *testing.T) {
	_, srv := watchesServer(t)

	requireEnabledStates(t, srv)

	added := sendWatch(t, srv, http.MethodPost, "/api/watches", `{"url":"https://www.ticketline.pt/evento/fado-hub-500/","label":"  Fado  "}`, http.StatusCreated)
	if added.Slug != "fado-hub-500" || added.Label != "Fado" || !added.Enabled || added.HubID != 500 {
		t.Errorf("added = %+v", added)
	}

	expectStatus(t, srv, http.MethodPost, "/api/watches", `{"url":"fado-hub-500"}`, http.StatusConflict)

	for _, c := range []struct{ body, label string }{
		{`{"enabled":false}`, "Fado"},
		{`{"label":"Fado Lisboa"}`, "Fado Lisboa"},
	} {
		if u := sendWatch(t, srv, http.MethodPatch, "/api/watches/fado-hub-500", c.body, http.StatusOK); u.Enabled || u.Label != c.label {
			t.Errorf("PATCH %s = %+v", c.body, u)
		}
	}

	requireEnabledStates(t, srv, false)
}

// requireEnabledStates checks the listed watches' enabled flags, in order.
func requireEnabledStates(t *testing.T, srv *httptest.Server, want ...bool) {
	t.Helper()
	var list []watchResponse
	getJSON(t, srv, "/api/watches", &list)
	got := make([]bool, len(list))
	for i, w := range list {
		got[i] = w.Enabled
	}
	if !slices.Equal(got, want) {
		t.Errorf("enabled states = %v, want %v (list %+v)", got, want, list)
	}
}

// TestWatchRoutesAnswer500WhenTheDatabaseFails covers the internal-error
// answer of the watch routes.
func TestWatchRoutesAnswer500WhenTheDatabaseFails(t *testing.T) {
	app, srv := watchesServer(t)
	app.db.Close()
	for _, c := range []struct{ method, path, body string }{
		{http.MethodGet, "/api/watches", ""},
		{http.MethodPost, "/api/watches", `{"url":"fado-hub-500"}`},
		{http.MethodPatch, "/api/watches/fado-hub-500", `{"enabled":false}`},
	} {
		expectStatus(t, srv, c.method, c.path, c.body, http.StatusInternalServerError)
	}
}

func TestAddWatchRejectsBadInput(t *testing.T) {
	_, srv := watchesServer(t)
	for name, body := range map[string]string{
		"not json":   `x`,
		"empty":      `{}`,
		"other host": `{"url":"https://evil.example/evento/fado-hub-500"}`,
		"no id":      `{"url":"https://www.ticketline.pt/evento/fado-hub"}`,
		"other path": `{"url":"https://www.ticketline.pt/agenda/fado-hub-500"}`,
		"long label": `{"url":"fado-hub-500","label":"` + strings.Repeat("x", 81) + `"}`,
		"too big":    `{"url":"fado-hub-500","label":"` + strings.Repeat("x", 5000) + `"}`,
	} {
		if code, _ := send(t, srv, http.MethodPost, "/api/watches", body); code != http.StatusBadRequest {
			t.Errorf("%s: POST = %d, want 400", name, code)
		}
	}
	if _, body := send(t, srv, http.MethodGet, "/api/watches", ""); strings.TrimSpace(body) != "[]" {
		t.Errorf("a rejected POST left watches behind: %s", body)
	}
}

func TestUpdateWatchErrors(t *testing.T) {
	_, srv := watchesServer(t)
	if code, _ := send(t, srv, http.MethodPatch, "/api/watches/missing-9", `{"enabled":false}`); code != http.StatusNotFound {
		t.Errorf("PATCH unknown = %d, want 404", code)
	}
	send(t, srv, http.MethodPost, "/api/watches", `{"url":"fado-hub-500"}`)
	for _, body := range []string{`{}`, `x`, `{"label":"` + strings.Repeat("x", 81) + `"}`} {
		if code, _ := send(t, srv, http.MethodPatch, "/api/watches/fado-hub-500", body); code != http.StatusBadRequest {
			t.Errorf("PATCH %.20q = %d, want 400", body, code)
		}
	}
}

// addWatches adds n enabled watches, hub-1 to hub-n, through the API.
func addWatches(t *testing.T, srv *httptest.Server, n int) {
	t.Helper()
	for i := 1; i <= n; i++ {
		if code, body := send(t, srv, http.MethodPost, "/api/watches", fmt.Sprintf(`{"url":"hub-%d"}`, i)); code != http.StatusCreated {
			t.Fatalf("POST hub-%d = %d %s", i, code, body)
		}
	}
}

// isCapError reports whether a response is the enabled-watch cap's refusal:
// 409 with its own message, so the dashboard never mistakes it for the rate
// limiter's 429 or the duplicate's 409.
func isCapError(code int, body string) bool {
	var e errorResponse
	return code == http.StatusConflict && json.Unmarshal([]byte(body), &e) == nil && e.Error == errTooManyWatches
}

func TestTheWatchPastTheCapIsRefused(t *testing.T) {
	_, srv := watchesServer(t)
	addWatches(t, srv, maxEnabledWatches)

	code, body := send(t, srv, http.MethodPost, "/api/watches", `{"url":"one-more-999"}`)
	if !isCapError(code, body) {
		t.Fatalf("POST watch %d = %d %s, want 409 %q", maxEnabledWatches+1, code, body, errTooManyWatches)
	}
	if !strings.Contains(body, strconv.Itoa(maxEnabledWatches)) {
		t.Errorf("the cap error %s does not say what the cap is", body)
	}

	// Disabling one frees its place.
	if code, body := send(t, srv, http.MethodPatch, "/api/watches/hub-1", `{"enabled":false}`); code != http.StatusOK {
		t.Fatalf("PATCH hub-1 enabled=false = %d %s", code, body)
	}
	if code, body := send(t, srv, http.MethodPost, "/api/watches", `{"url":"one-more-999"}`); code != http.StatusCreated {
		t.Fatalf("POST after disabling one = %d %s, want 201", code, body)
	}

	// Re-enabling takes a place too.
	if code, body := send(t, srv, http.MethodPatch, "/api/watches/hub-1", `{"enabled":true}`); !isCapError(code, body) {
		t.Errorf("PATCH hub-1 enabled=true past the cap = %d %s, want 409 %q", code, body, errTooManyWatches)
	}
	// Renaming a disabled watch at the cap is fine.
	if code, body := send(t, srv, http.MethodPatch, "/api/watches/hub-1", `{"label":"Old"}`); code != http.StatusOK {
		t.Errorf("PATCH hub-1 label at the cap = %d %s, want 200", code, body)
	}
}

// postConcurrently POSTs a distinct watch from each of n goroutines, calls
// release once wait returns (long enough for the requests to reach the lock;
// well inside the 5 s busy_timeout they wait on it with) and returns the
// status codes.
func postConcurrently(t *testing.T, srv *httptest.Server, n int, wait func(), release func() error) []int {
	t.Helper()
	codes := make([]int, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/watches", strings.NewReader(fmt.Sprintf(`{"url":"racer-%d"}`, 900+i)))
			req.Header.Set(CustomHeader, "test")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Error(err)
				return
			}
			resp.Body.Close()
			codes[i] = resp.StatusCode
		}()
	}
	wait()
	err := release()
	// Wait for the racers even when release failed: one calling t.Error
	// after the test has ended would panic.
	wg.Wait()
	if err != nil {
		t.Fatal(err)
	}
	return codes
}

// Concurrent adds at the cap cannot both take the last place: the count and
// the insert share one IMMEDIATE transaction on the production DSN. Another
// connection holds the write lock while the requests arrive and lets go once
// they are all waiting, so a count taken outside the transaction would see
// the last place free in every one of them.
func TestConcurrentAddsCannotPassTheCap(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "scanner.db")
	db, err := store.Open(ctx, store.Options{Path: path, AllowEmpty: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	srv := httptest.NewServer(RequireCustomHeader(NewApp(db, nil).NewMux()))
	t.Cleanup(srv.Close)
	addWatches(t, srv, maxEnabledWatches-1)

	other, err := store.OpenSQLite(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { other.Close() })
	lock, err := other.BeginTx(ctx, nil) // IMMEDIATE: takes the write lock
	if err != nil {
		t.Fatal(err)
	}

	const racers = 8
	codes := postConcurrently(t, srv, racers, func() { time.Sleep(200 * time.Millisecond) }, lock.Commit)

	created := 0
	for _, c := range codes {
		switch c {
		case http.StatusCreated:
			created++
		case http.StatusConflict:
		default:
			t.Errorf("a concurrent POST answered %d, want 201 or 409", c)
		}
	}
	var enabled int
	if err := db.QueryRow(`SELECT COUNT(*) FROM watches WHERE enabled`).Scan(&enabled); err != nil {
		t.Fatal(err)
	}
	if created != 1 || enabled != maxEnabledWatches {
		t.Errorf("%d concurrent POSTs created %d, %d enabled; want 1 created and %d enabled", racers, created, enabled, maxEnabledWatches)
	}
}

func TestWatchMutationsNeedTheCustomHeader(t *testing.T) {
	_, srv := watchesServer(t)
	for _, c := range []struct{ method, path string }{
		{http.MethodPost, "/api/watches"}, {http.MethodPatch, "/api/watches/x-1"},
	} {
		req, _ := http.NewRequest(c.method, srv.URL+c.path, strings.NewReader(`{"url":"fado-hub-500"}`))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s %s without the header = %d, want 403", c.method, c.path, resp.StatusCode)
		}
	}
}

// A disabled watch keeps its events and drops out of the run log, so a
// retired hub neither colours the header nor trips the empty-hub alerts.
func TestDisabledWatchKeepsEventsAndLeavesTheRunLog(t *testing.T) {
	app, srv := watchesServer(t)
	app.SetRuns(&fakeRuns{sum: runs.Summary{
		Latest: []runs.HubStatus{{Record: runs.Record{HubID: 500, HubSlug: "fado-hub-500"}}, {Record: runs.Record{HubID: 600, HubSlug: "other-600"}}},
		Runs:   []runs.Record{{HubID: 500, HubSlug: "fado-hub-500"}, {HubID: 600, HubSlug: "other-600"}},
	}})
	if _, err := app.db.Exec(`INSERT INTO events (id, slug, title, url, hub_slug) VALUES (1, 's', 'Show', 'https://x', 'fado-hub-500')`); err != nil {
		t.Fatal(err)
	}
	send(t, srv, http.MethodPost, "/api/watches", `{"url":"fado-hub-500"}`)
	send(t, srv, http.MethodPatch, "/api/watches/fado-hub-500", `{"enabled":false}`)

	_, body := send(t, srv, http.MethodGet, "/api/runs", "")
	var sum runs.Summary
	if err := json.Unmarshal([]byte(body), &sum); err != nil {
		t.Fatal(err)
	}
	if len(sum.Latest) != 1 || sum.Latest[0].HubSlug != "other-600" || len(sum.Runs) != 1 {
		t.Errorf("runs after disabling fado-hub-500 = %s", body)
	}
	_, metrics := send(t, srv, http.MethodGet, "/metrics", "")
	if strings.Contains(metrics, "fado-hub-500") || !strings.Contains(metrics, "other-600") {
		t.Errorf("metrics still carry the disabled hub:\n%s", metrics)
	}
	_, events := send(t, srv, http.MethodGet, "/api/events", "")
	if !strings.Contains(events, `"hub_slug":"fado-hub-500"`) {
		t.Errorf("the disabled hub's event is gone from /api/events: %s", events)
	}
}
