package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"
)

// fakeClock is a settable clock for the limiter, so tests advance time
// instead of sleeping.
type fakeClock struct{ t time.Time }

func (c *fakeClock) Now() time.Time          { return c.t }
func (c *fakeClock) Advance(d time.Duration) { c.t = c.t.Add(d) }

func newTestLimiter(t *testing.T, trusted ...string) (*RateLimiter, *fakeClock) {
	t.Helper()
	var prefixes []netip.Prefix
	for _, s := range trusted {
		prefixes = append(prefixes, netip.MustParsePrefix(s))
	}
	clock := &fakeClock{t: time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)}
	l := NewRateLimiter(prefixes)
	l.now = clock.Now
	return l, clock
}

// limitedApp is an App over a test database with the limiter installed.
func limitedApp(t *testing.T, l *RateLimiter) http.Handler {
	t.Helper()
	app := NewApp(setupTestDB(t), nil)
	app.SetRateLimiter(l)
	return RequireCustomHeader(app.NewMux())
}

// do sends one request from remoteAddr and returns the recorder.
func do(h http.Handler, method, path, remoteAddr string, header map[string]string) *httptest.ResponseRecorder {
	var body *strings.Reader
	if method == http.MethodPatch {
		body = strings.NewReader(`{"purchased":true}`)
	} else {
		body = strings.NewReader("")
	}
	req := httptest.NewRequest(method, path, body)
	req.RemoteAddr = remoteAddr
	req.Header.Set(CustomHeader, "ticket-scanner")
	req.Header.Set("Content-Type", "application/json")
	for k, v := range header {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestRetriggerPastTheClientBudgetIs429WithRetryAfter(t *testing.T) {
	l, clock := newTestLimiter(t)
	h := limitedApp(t, l)
	const me, other = "192.0.2.1:5000", "198.51.100.7:6000"

	for i := 0; i < clientBudget.burst; i++ {
		if rec := do(h, http.MethodPost, "/api/events/1/retrigger", me, nil); rec.Code == http.StatusTooManyRequests {
			t.Fatalf("request %d of %d was limited", i+1, clientBudget.burst)
		}
	}
	rec := do(h, http.MethodPost, "/api/events/1/retrigger", me, nil)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("request %d: status %d, want 429", clientBudget.burst+1, rec.Code)
	}
	if got := rec.Header().Get("Retry-After"); got != "2" {
		t.Errorf("Retry-After = %q, want %q (one token at %d/min)", got, "2", clientBudget.perMinute)
	}
	if !strings.Contains(rec.Body.String(), `"error"`) {
		t.Errorf("429 body = %q, want a JSON error", rec.Body.String())
	}

	// Another address has its own budget.
	if rec := do(h, http.MethodPost, "/api/events/1/retrigger", other, nil); rec.Code == http.StatusTooManyRequests {
		t.Errorf("another address was limited")
	}

	// GET routes are never limited, even for the limited address.
	for i := 0; i < 3*clientBudget.burst; i++ {
		for _, path := range []string{"/api/events", "/api/events/1", "/api/watches", "/api/notifications", "/healthz"} {
			if rec := do(h, http.MethodGet, path, me, nil); rec.Code == http.StatusTooManyRequests {
				t.Fatalf("GET %s was limited", path)
			}
		}
	}

	// Once Retry-After has passed, the address may mutate again.
	clock.Advance(2 * time.Second)
	if rec := do(h, http.MethodPost, "/api/events/1/retrigger", me, nil); rec.Code == http.StatusTooManyRequests {
		t.Errorf("still limited after Retry-After")
	}
}

func TestEveryMutatingRouteIsLimited(t *testing.T) {
	routes := []struct{ method, path string }{
		{http.MethodPost, "/api/events/1/retrigger"},
		{http.MethodPatch, "/api/events/1/purchased"},
		{http.MethodDelete, "/api/events/1"},
		{http.MethodPost, "/api/watches"},
		{http.MethodPatch, "/api/watches/some-hub"},
	}
	for _, rt := range routes {
		t.Run(rt.method+" "+rt.path, func(t *testing.T) {
			l, _ := newTestLimiter(t)
			h := limitedApp(t, l)
			var last int
			for i := 0; i <= clientBudget.burst; i++ {
				last = do(h, rt.method, rt.path, "192.0.2.1:5000", nil).Code
			}
			if last != http.StatusTooManyRequests {
				t.Errorf("request %d: status %d, want 429", clientBudget.burst+1, last)
			}
		})
	}
}

func TestGlobalRouteBudgetBitesAcrossAddresses(t *testing.T) {
	l, _ := newTestLimiter(t)
	h := limitedApp(t, l)

	for i := 0; i < routeBudget.burst; i++ {
		addr := fmt.Sprintf("203.0.113.%d:4000", i%250+1)
		if i >= 250 {
			addr = fmt.Sprintf("198.51.100.%d:4000", i%250+1)
		}
		if rec := do(h, http.MethodPost, "/api/events/1/retrigger", addr, nil); rec.Code == http.StatusTooManyRequests {
			t.Fatalf("request %d of the route budget was limited", i+1)
		}
	}
	rec := do(h, http.MethodPost, "/api/events/1/retrigger", "192.0.2.99:4000", nil)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("a fresh address past the route budget: status %d, want 429", rec.Code)
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Errorf("429 without Retry-After")
	}
	// Another route keeps its own budget.
	if rec := do(h, http.MethodPatch, "/api/events/1/purchased", "192.0.2.99:4000", nil); rec.Code == http.StatusTooManyRequests {
		t.Errorf("another route was limited by the retrigger budget")
	}
}

func TestSpoofedForwardedForFromUntrustedPeerDoesNotChangeKey(t *testing.T) {
	l, _ := newTestLimiter(t) // trusts no proxy
	h := limitedApp(t, l)
	const peer = "192.0.2.1:5000"

	for i := 0; i < clientBudget.burst; i++ {
		do(h, http.MethodPost, "/api/events/1/retrigger", peer, map[string]string{
			"X-Forwarded-For": fmt.Sprintf("10.9.8.%d", i+1),
		})
	}
	rec := do(h, http.MethodPost, "/api/events/1/retrigger", peer, map[string]string{
		"X-Forwarded-For": "10.9.9.9",
	})
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("a new X-Forwarded-For escaped the peer's budget: status %d, want 429", rec.Code)
	}
}

func TestClientKey(t *testing.T) {
	cases := []struct {
		name    string
		trusted []string
		peer    string
		xff     []string
		want    string
	}{
		{"no proxy trusted: the peer", nil, "192.0.2.1:5000", []string{"203.0.113.5"}, "192.0.2.1"},
		{"untrusted peer: header ignored", []string{"10.0.0.0/8"}, "192.0.2.1:5000", []string{"203.0.113.5"}, "192.0.2.1"},
		{"trusted peer: forwarded client", []string{"10.0.0.0/8"}, "10.0.0.1:5000", []string{"203.0.113.5"}, "203.0.113.5"},
		{"trusted peer: spoofed left entry ignored", []string{"10.0.0.0/8"}, "10.0.0.1:5000", []string{"1.1.1.1, 203.0.113.5"}, "203.0.113.5"},
		{"trusted peer: chain of trusted proxies skipped", []string{"10.0.0.0/8"}, "10.0.0.1:5000", []string{"1.1.1.1, 203.0.113.5, 10.1.1.1"}, "203.0.113.5"},
		{"trusted peer: several header lines", []string{"10.0.0.0/8"}, "10.0.0.1:5000", []string{"1.1.1.1", "203.0.113.5"}, "203.0.113.5"},
		{"trusted peer: no header", []string{"10.0.0.0/8"}, "10.0.0.1:5000", nil, "10.0.0.1"},
		{"trusted peer: garbage header", []string{"10.0.0.0/8"}, "10.0.0.1:5000", []string{"not-an-ip"}, "10.0.0.1"},
		{"IPv6 peer: its /64", nil, "[2001:db8:1:2:3:4:5:6]:5000", nil, "2001:db8:1:2::/64"},
		{"IPv4-mapped IPv6 peer", nil, "[::ffff:192.0.2.1]:5000", nil, "192.0.2.1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l, _ := newTestLimiter(t, tc.trusted...)
			req := httptest.NewRequest(http.MethodPost, "/api/watches", nil)
			req.RemoteAddr = tc.peer
			for _, v := range tc.xff {
				req.Header.Add("X-Forwarded-For", v)
			}
			if got := l.clientKey(req); got != tc.want {
				t.Errorf("clientKey = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestLimiterMemoryStaysBounded(t *testing.T) {
	l, clock := newTestLimiter(t)
	l.maxKeys = 100

	for i := 0; i < 10_000; i++ {
		l.allow(fmt.Sprintf("key-%d", i), "POST /api/watches")
		if n := len(l.clients); n > l.maxKeys {
			t.Fatalf("after %d keys the limiter holds %d, want at most %d", i+1, n, l.maxKeys)
		}
	}

	// Keys idle long enough to have refilled are dropped.
	clock.Advance(clientBudget.idleAfter() + time.Second)
	l.allow("fresh", "POST /api/watches")
	if n := len(l.clients); n != 1 {
		t.Errorf("after the idle period the limiter holds %d keys, want 1", n)
	}
}

func TestLimiterAtCapacityKeepsLimitingActiveClients(t *testing.T) {
	// A flood of new addresses must not reset a client that is out of budget
	// (evicting it would give it a full bucket again).
	l, clock := newTestLimiter(t)
	l.maxKeys = 10
	for i := 0; i < clientBudget.burst; i++ {
		l.allow("abuser", fmt.Sprintf("route-%d", i))
	}
	for i := 0; i < 50; i++ {
		clock.Advance(time.Millisecond)
		l.allow(fmt.Sprintf("flood-%d", i), "other-route")
	}
	if ok, _ := l.allow("abuser", "fresh-route"); ok {
		t.Errorf("the abuser got a fresh budget after a flood of new keys")
	}
}
