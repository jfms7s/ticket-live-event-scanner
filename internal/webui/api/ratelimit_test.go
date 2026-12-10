package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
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

// retriggerLimited sends a retrigger from client and reports whether it got a 429.
func retriggerLimited(h http.Handler, client string) bool {
	return do(h, http.MethodPost, "/api/events/1/retrigger", client, nil).Code == http.StatusTooManyRequests
}

// requireGETsUnlimited checks GET routes are never limited, even for a
// client that has used up its budget.
func requireGETsUnlimited(t *testing.T, h http.Handler, client string) {
	t.Helper()
	for i := 0; i < 3*clientBudget.burst; i++ {
		for _, path := range []string{"/api/events", "/api/events/1", "/api/watches", "/api/notifications", "/healthz"} {
			if rec := do(h, http.MethodGet, path, client, nil); rec.Code == http.StatusTooManyRequests {
				t.Fatalf("GET %s was limited", path)
			}
		}
	}
}

func TestRetriggerPastTheClientBudgetIs429WithRetryAfter(t *testing.T) {
	l, clock := newTestLimiter(t)
	h := limitedApp(t, l)
	const me, other = "192.0.2.1:5000", "198.51.100.7:6000"

	for i := 0; i < clientBudget.burst; i++ {
		if retriggerLimited(h, me) {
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
	if retriggerLimited(h, other) {
		t.Errorf("another address was limited")
	}
	requireGETsUnlimited(t, h, me)

	// Once Retry-After has passed, the address may mutate again.
	clock.Advance(2 * time.Second)
	if retriggerLimited(h, me) {
		t.Errorf("still limited after Retry-After")
	}
}

type route struct{ method, path string }

// forEachRoute runs fn as a subtest per route, each on a fresh limiter.
func forEachRoute(t *testing.T, routes []route, fn func(t *testing.T, h http.Handler, rt route)) {
	t.Helper()
	for _, rt := range routes {
		t.Run(rt.method+" "+rt.path, func(t *testing.T) {
			l, _ := newTestLimiter(t)
			fn(t, limitedApp(t, l), rt)
		})
	}
}

func TestEveryMutatingRouteIsLimited(t *testing.T) {
	routes := []route{
		{http.MethodPost, "/api/events/1/retrigger"},
		{http.MethodPatch, "/api/events/1/purchased"},
		{http.MethodDelete, "/api/events/1"},
		{http.MethodPost, "/api/watches"},
		{http.MethodPatch, "/api/watches/some-hub"},
	}
	forEachRoute(t, routes, func(t *testing.T, h http.Handler, rt route) {
		var last int
		for i := 0; i <= clientBudget.burst; i++ {
			last = do(h, rt.method, rt.path, "192.0.2.1:5000", nil).Code
		}
		if last != http.StatusTooManyRequests {
			t.Errorf("request %d: status %d, want 429", clientBudget.burst+1, last)
		}
	})
}

func TestRouteBudgetBitesAcrossAddressesOnOutboundRoutes(t *testing.T) {
	l, _ := newTestLimiter(t)
	h := limitedApp(t, l)

	for i := 0; i < routeBudget.burst; i++ {
		addr := fmt.Sprintf("203.0.%d.%d:4000", i/250, i%250+1)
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
	// Another outbound route keeps its own budget.
	if rec := do(h, http.MethodPatch, "/api/events/1/purchased", "192.0.2.99:4000", nil); rec.Code == http.StatusTooManyRequests {
		t.Errorf("another route was limited by the retrigger budget")
	}
}

func TestRoutesWithoutOutboundWorkHaveNoSharedBudget(t *testing.T) {
	routes := []route{
		{http.MethodDelete, "/api/events/1"},
		{http.MethodPatch, "/api/watches/some-hub"},
	}
	forEachRoute(t, routes, func(t *testing.T, h http.Handler, rt route) {
		// Many addresses, each within its own budget, never share one.
		for i := 0; i < 2*routeBudget.burst; i++ {
			addr := fmt.Sprintf("203.0.%d.%d:4000", i/250, i%250+1)
			if rec := do(h, rt.method, rt.path, addr, nil); rec.Code == http.StatusTooManyRequests {
				t.Fatalf("request %d from a fresh address was limited", i+1)
			}
		}
	})
}

func TestHostileClientsDoNotStarveAnOutboundRoute(t *testing.T) {
	l, clock := newTestLimiter(t)
	const route = "POST /api/events/{id}/retrigger"

	// Two addresses hammer the route for ten minutes, 20 requests a second
	// each; a third retries once every 30 seconds and must always get
	// through.
	for tick := 0; tick < 10*60*20; tick++ {
		clock.Advance(50 * time.Millisecond)
		l.allow("hostile-1", route)
		l.allow("hostile-2", route)
		if tick%(30*20) == 0 {
			if ok, _ := l.allow("honest", route); !ok {
				t.Fatalf("after %v the honest client was limited", time.Duration(tick)*50*time.Millisecond)
			}
		}
	}
}

func TestRequestRejectedByItsClientBudgetTakesNoRouteToken(t *testing.T) {
	l, _ := newTestLimiter(t)
	const route = "POST /api/watches"

	for i := 0; i < 10*clientBudget.burst; i++ {
		l.allow("abuser", route)
	}
	if got, want := l.routes[route].tokens, float64(routeBudget.burst-clientBudget.burst); got != want {
		t.Errorf("route tokens = %v, want %v (only the granted requests are charged)", got, want)
	}
}

func TestRequestRejectedByTheRouteBudgetAddsNoClient(t *testing.T) {
	l, _ := newTestLimiter(t)
	const route = "POST /api/watches"

	for i := 0; i < routeBudget.burst; i++ {
		if ok, _ := l.allow(fmt.Sprintf("key-%d", i), route); !ok {
			t.Fatalf("request %d of the route budget was limited", i+1)
		}
	}
	for i := 0; i < 100; i++ {
		if ok, _ := l.allow(fmt.Sprintf("late-%d", i), route); ok {
			t.Fatalf("request past the route budget was allowed")
		}
	}
	if n := len(l.clients); n != routeBudget.burst {
		t.Errorf("the limiter holds %d keys, want %d (rejected requests add none)", n, routeBudget.burst)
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
		{"trusted peer: forwarded IPv4 with a port", []string{"10.0.0.0/8"}, "10.0.0.1:5000", []string{"203.0.113.5:5678"}, "203.0.113.5"},
		{"trusted peer: forwarded IPv6 in brackets", []string{"10.0.0.0/8"}, "10.0.0.1:5000", []string{"[2001:db8:1:2::1]"}, "2001:db8:1:2::/64"},
		{"trusted peer: forwarded IPv6 in brackets with a port", []string{"10.0.0.0/8"}, "10.0.0.1:5000", []string{"[2001:db8:1:2::1]:443"}, "2001:db8:1:2::/64"},
		{"trusted peer: trusted hop with a port skipped", []string{"10.0.0.0/8"}, "10.0.0.1:5000", []string{"203.0.113.5, 10.1.1.1:80"}, "203.0.113.5"},
		{"trusted peer: bare IPv6", []string{"10.0.0.0/8"}, "10.0.0.1:5000", []string{"2001:db8:1:2::1"}, "2001:db8:1:2::/64"},
		{"trusted peer: unclosed bracket", []string{"10.0.0.0/8"}, "10.0.0.1:5000", []string{"[2001:db8::1"}, "10.0.0.1"},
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
	// (evicting it would give it a full bucket again). Eviction drops the
	// fullest of a sample of at least two keys, and every flood key holds
	// more tokens than the abuser, so this holds whatever order the map
	// yields its keys in.
	l, clock := newTestLimiter(t)
	l.maxKeys = 10
	for i := 0; i < clientBudget.burst; i++ {
		l.allow("abuser", "")
	}
	for i := 0; i < 1000; i++ {
		clock.Advance(time.Millisecond)
		l.allow(fmt.Sprintf("flood-%d", i), "")
		if _, ok := l.clients["abuser"]; !ok {
			t.Fatalf("flood key %d evicted the abuser", i)
		}
	}
	if ok, _ := l.allow("abuser", ""); ok {
		t.Errorf("the abuser got a fresh budget after a flood of new keys")
	}
}

func TestLimiterAtCapacityDoesNotScanEveryKey(t *testing.T) {
	l, clock := newTestLimiter(t)
	l.maxKeys = 1000
	inspected := 0
	l.inspect = func() { inspected++ }

	for i := 0; i < l.maxKeys; i++ {
		l.allow(fmt.Sprintf("key-%d", i), "")
	}
	inspected = 0
	const newKeys = 100
	for i := 0; i < newKeys; i++ {
		clock.Advance(time.Millisecond)
		l.allow(fmt.Sprintf("new-%d", i), "")
	}
	if max := newKeys * evictionSample; inspected == 0 || inspected > max {
		t.Errorf("%d new keys at the cap inspected %d buckets, want 1 to %d", newKeys, inspected, max)
	}
	if n := len(l.clients); n != l.maxKeys {
		t.Errorf("the limiter holds %d keys, want %d", n, l.maxKeys)
	}
}

func TestIdleKeysAreSweptAfterACapEviction(t *testing.T) {
	// Evicting must not make the keys it looks at seem recently used.
	l, clock := newTestLimiter(t)
	l.maxKeys = 10
	for i := 0; i < l.maxKeys; i++ {
		l.allow(fmt.Sprintf("old-%d", i), "")
	}
	clock.Advance(clientBudget.idleAfter() / 2)
	l.allow("new", "") // at the cap: evicts one old key

	clock.Advance(clientBudget.idleAfter()/2 + time.Second)
	l.allow("fresh", "")
	for k := range l.clients {
		if strings.HasPrefix(k, "old-") {
			t.Errorf("%s, untouched for longer than the idle period, was not swept", k)
		}
	}
	if n := len(l.clients); n != 2 {
		t.Errorf("the limiter holds %d keys, want 2 (new and fresh)", n)
	}
}

func TestAllowConcurrentlyGrantsNoMoreThanTheBudget(t *testing.T) {
	l, _ := newTestLimiter(t)
	const route = "POST /api/watches"
	const workers, each = 50, 20

	var granted, grantedOne atomic.Int64
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < each; i++ {
				// One shared client, and many distinct ones on a shared route.
				if ok, _ := l.allow("one", ""); ok {
					grantedOne.Add(1)
				}
				if ok, _ := l.allow(fmt.Sprintf("w%d-%d", w, i), route); ok {
					granted.Add(1)
				}
			}
		}()
	}
	wg.Wait()
	if got := grantedOne.Load(); got != int64(clientBudget.burst) {
		t.Errorf("one client was granted %d, want %d", got, clientBudget.burst)
	}
	if got := granted.Load(); got != int64(routeBudget.burst) {
		t.Errorf("the route granted %d, want %d", got, routeBudget.burst)
	}
}
