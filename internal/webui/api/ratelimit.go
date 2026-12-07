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
	// routeBudget is per route, shared by every client. It still bites when
	// all requests arrive from one proxy address that is not trusted.
	routeBudget = budget{burst: 60, perMinute: 60}
)

// defaultMaxKeys caps how many client addresses the limiter remembers.
const defaultMaxKeys = 10_000

// interval is the time to earn one token.
func (b budget) interval() time.Duration { return time.Minute / time.Duration(b.perMinute) }

// idleAfter is how long an unused bucket takes to refill completely; after
// that it is the same as a new one and can be forgotten.
func (b budget) idleAfter() time.Duration { return time.Duration(b.burst) * b.interval() }

// bucket is a token bucket; tokens is as of last.
type bucket struct {
	tokens float64
	last   time.Time
}

// refill brings b up to now under budget g.
func (b *bucket) refill(g budget, now time.Time) {
	if elapsed := now.Sub(b.last); elapsed > 0 {
		b.tokens = math.Min(float64(g.burst), b.tokens+float64(elapsed)/float64(g.interval()))
	}
	b.last = now
}

// wait is how long until b holds a whole token under budget g.
func (b *bucket) wait(g budget) time.Duration {
	if b.tokens >= 1 {
		return 0
	}
	return time.Duration((1 - b.tokens) * float64(g.interval()))
}

// RateLimiter limits the mutating routes with token buckets kept in memory:
// one per client address and one per route. A request needs a token from
// both; past either, it gets 429 with Retry-After.
type RateLimiter struct {
	// trusted are the proxies whose X-Forwarded-For names the client.
	trusted []netip.Prefix
	now     func() time.Time
	// maxKeys caps len(clients).
	maxKeys int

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

// Limit wraps next, the handler of the mutating route route, with the limit.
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

// allow takes a token from the client's bucket and the route's if both have
// one. Otherwise it takes none and says how long until both would.
func (l *RateLimiter) allow(client, route string) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()

	if now.Sub(l.lastSweep) >= clientBudget.idleAfter() {
		l.sweepIdle(now)
	}
	c, ok := l.clients[client]
	if !ok {
		if len(l.clients) >= l.maxKeys {
			l.makeRoom(now)
		}
		c = &bucket{tokens: float64(clientBudget.burst), last: now}
		l.clients[client] = c
	}
	rt, ok := l.routes[route]
	if !ok {
		// Routes are the fixed set of mutating patterns: no bound needed.
		rt = &bucket{tokens: float64(routeBudget.burst), last: now}
		l.routes[route] = rt
	}
	c.refill(clientBudget, now)
	rt.refill(routeBudget, now)

	if c.tokens < 1 || rt.tokens < 1 {
		return false, max(c.wait(clientBudget), rt.wait(routeBudget))
	}
	c.tokens--
	rt.tokens--
	return true, 0
}

// sweepIdle forgets every client bucket that has refilled completely: it
// behaves exactly like a new one.
func (l *RateLimiter) sweepIdle(now time.Time) {
	l.lastSweep = now
	for k, b := range l.clients {
		if now.Sub(b.last) >= clientBudget.idleAfter() {
			delete(l.clients, k)
		}
	}
}

// makeRoom frees a slot when the limiter is full: idle buckets first, else
// the fullest one, whose loss changes least (a forgotten client comes back
// with a full bucket, so dropping one that is out of budget would reset it).
func (l *RateLimiter) makeRoom(now time.Time) {
	l.sweepIdle(now)
	if len(l.clients) < l.maxKeys {
		return
	}
	var fullest string
	most := -1.0
	for k, b := range l.clients {
		b.refill(clientBudget, now)
		if b.tokens > most {
			fullest, most = k, b.tokens
		}
	}
	delete(l.clients, fullest)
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
			hop, err := netip.ParseAddr(strings.TrimSpace(hops[i]))
			if err != nil {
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

func (l *RateLimiter) isTrusted(addr netip.Addr) bool {
	for _, p := range l.trusted {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}
