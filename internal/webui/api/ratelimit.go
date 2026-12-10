package api

import (
	"math"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"
)

// budget is a token bucket's size: burst requests at once, refilled at
// perMinute.
type budget struct {
	burst     int
	perMinute int
}

// The budgets for the mutating routes. A person clicking in the dashboard
// sends one request per click (retry, Bought, delete, add or toggle a
// watch) and nothing mutates on a timer, so these leave room for a burst of
// clicks while keeping one client from sending a stream of Telegram
// messages, invite emails or scrape load.
var (
	// clientBudget is per client address, shared by all mutating routes.
	clientBudget = budget{burst: 30, perMinute: 30}
	// routeBudget is per route, shared by every client, and only on the
	// routes that make the server send or fetch something. It caps what a
	// flood from many addresses can make the notifier send or the scraper
	// fetch. It is ten times one client's so that starving it takes many
	// addresses, not two.
	routeBudget = budget{burst: 300, perMinute: 300}
)

const (
	// defaultMaxKeys caps how many client addresses the limiter remembers.
	defaultMaxKeys = 10_000
	// evictionSample is how many keys a new one at the cap looks at to
	// choose one to forget.
	evictionSample = 8
)

// interval is the time to earn one token.
func (b budget) interval() time.Duration { return time.Minute / time.Duration(b.perMinute) }

// idleAfter is how long an unused bucket takes to refill completely; after
// that it is the same as a new one and can be forgotten.
func (b budget) idleAfter() time.Duration { return time.Duration(b.burst) * b.interval() }

// bucket is a token bucket; tokens is as of last, the time a token was last
// taken.
type bucket struct {
	tokens float64
	last   time.Time
}

// tokensAt is how many tokens b holds at now under budget g. It changes
// nothing: last moves only when a token is taken, which is what the idle
// sweep relies on.
func (b *bucket) tokensAt(g budget, now time.Time) float64 {
	t := b.tokens
	if elapsed := now.Sub(b.last); elapsed > 0 {
		t += float64(elapsed) / float64(g.interval())
	}
	return math.Min(float64(g.burst), t)
}

// wait is how long until a bucket holding tokens holds a whole one under
// budget g.
func wait(g budget, tokens float64) time.Duration {
	if tokens >= 1 {
		return 0
	}
	return time.Duration((1 - tokens) * float64(g.interval()))
}

// RateLimiter limits the mutating routes with token buckets kept in memory:
// one per client address, and one per route on the routes that make the
// server send or fetch. A request needs a token from each of its buckets;
// past either, it gets 429 with Retry-After.
type RateLimiter struct {
	// trusted are the proxies whose X-Forwarded-For names the client.
	trusted []netip.Prefix
	now     func() time.Time
	// maxKeys caps len(clients).
	maxKeys int
	// inspect, when set (by tests), is called for every client bucket the
	// sweep or an eviction looks at.
	inspect func()

	mu        sync.Mutex
	clients   map[string]*bucket
	routes    map[string]*bucket
	lastSweep time.Time
}

// NewRateLimiter returns a limiter that reads the client address from
// X-Forwarded-For only when the connection comes from one of trusted;
// otherwise, and by default (none), the client is the connection's peer.
func NewRateLimiter(trusted []netip.Prefix) *RateLimiter {
	return &RateLimiter{
		trusted: trusted,
		now:     time.Now,
		maxKeys: defaultMaxKeys,
		clients: make(map[string]*bucket),
		routes:  make(map[string]*bucket),
	}
}

// Limit wraps next with the limit. route names the per-route budget it
// shares with every client; empty for none (a route that only writes the
// database).
func (l *RateLimiter) Limit(route string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if ok, wait := l.allow(l.clientKey(r), route); !ok {
			secs := int(math.Ceil(wait.Seconds()))
			w.Header().Set("Retry-After", strconv.Itoa(max(secs, 1)))
			writeError(w, http.StatusTooManyRequests, "too many requests, try again later")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// allow takes a token from the client's bucket and, unless route is empty,
// the route's, if each has one. Otherwise it takes none, remembers no new
// client, and says how long until both would have one.
func (l *RateLimiter) allow(client, route string) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()

	if now.Sub(l.lastSweep) >= clientBudget.idleAfter() {
		l.sweepIdle(now)
	}

	c, known := l.clients[client]
	cTokens := float64(clientBudget.burst)
	if known {
		cTokens = c.tokensAt(clientBudget, now)
	}
	rt, rTokens := l.routeBucket(route, now)
	if cTokens < 1 || rTokens < 1 {
		d := wait(clientBudget, cTokens)
		if rt != nil {
			d = max(d, wait(routeBudget, rTokens))
		}
		return false, d
	}

	if !known {
		if len(l.clients) >= l.maxKeys {
			l.evictOne(now)
		}
		c = &bucket{}
		l.clients[client] = c
	}
	c.tokens, c.last = cTokens-1, now
	if rt != nil {
		rt.tokens, rt.last = rTokens-1, now
	}
	return true, 0
}

// routeBucket returns route's bucket, creating it on first use, and its
// tokens now; nil and +Inf when route is empty (no per-route budget).
func (l *RateLimiter) routeBucket(route string, now time.Time) (*bucket, float64) {
	if route == "" {
		return nil, math.Inf(1)
	}
	rt := l.routes[route]
	if rt == nil {
		// Routes are the fixed set of mutating patterns: no bound needed.
		rt = &bucket{tokens: float64(routeBudget.burst), last: now}
		l.routes[route] = rt
	}
	return rt, rt.tokensAt(routeBudget, now)
}

// sweepIdle forgets every client bucket that has refilled completely: it
// behaves exactly like a new one. It reads the whole table, so allow runs it
// at most once per idle period.
func (l *RateLimiter) sweepIdle(now time.Time) {
	l.lastSweep = now
	for k, b := range l.clients {
		l.inspected()
		if now.Sub(b.last) >= clientBudget.idleAfter() {
			delete(l.clients, k)
		}
	}
}

// evictOne frees a slot when the limiter is full. It looks at a few keys,
// in the map's (randomised) order, and forgets the fullest of them, whose
// loss changes least: a forgotten client comes back with a full bucket, so
// dropping one that is out of budget would reset it. Looking at a sample
// rather than every key keeps a flood of new addresses from holding the
// lock for a scan of the whole table each.
func (l *RateLimiter) evictOne(now time.Time) {
	var fullest string
	most, seen := -1.0, 0
	for k, b := range l.clients {
		l.inspected()
		if t := b.tokensAt(clientBudget, now); t > most {
			fullest, most = k, t
		}
		if seen++; seen == evictionSample {
			break
		}
	}
	delete(l.clients, fullest)
}

func (l *RateLimiter) inspected() {
	if l.inspect != nil {
		l.inspect()
	}
}

// clientKey is the address the client budget is kept under: the connection's
// peer, or, when the peer is a trusted proxy, the nearest untrusted address
// in X-Forwarded-For (entries to its left could have been written by the
// client). An IPv6 client is keyed by its /64, which one host can easily
// span.
func (l *RateLimiter) clientKey(r *http.Request) string {
	peer, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	addr := peer.Addr().Unmap()
	if l.isTrusted(addr) {
		hops := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
		for i := len(hops) - 1; i >= 0; i-- {
			hop, ok := parseHop(hops[i])
			if !ok {
				break
			}
			addr = hop.Unmap()
			if !l.isTrusted(addr) {
				break
			}
		}
	}
	if addr.Is6() {
		p, _ := addr.WithZone("").Prefix(64)
		return p.String()
	}
	return addr.String()
}

// parseHop reads one X-Forwarded-For entry: an address, optionally with a
// port ("192.0.2.1:5678", "[2001:db8::1]:443") or in brackets
// ("[2001:db8::1]").
func parseHop(s string) (netip.Addr, bool) {
	s = strings.TrimSpace(s)
	if a, err := netip.ParseAddr(s); err == nil {
		return a, true
	}
	if ap, err := netip.ParseAddrPort(s); err == nil {
		return ap.Addr(), true
	}
	if inner, ok := strings.CutPrefix(s, "["); ok {
		if inner, ok := strings.CutSuffix(inner, "]"); ok {
			if a, err := netip.ParseAddr(inner); err == nil && a.Is6() {
				return a, true
			}
		}
	}
	return netip.Addr{}, false
}

func (l *RateLimiter) isTrusted(addr netip.Addr) bool {
	for _, p := range l.trusted {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}
