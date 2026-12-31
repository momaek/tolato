package middleware

import (
	"net/http"
	"net/netip"
	"strconv"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/momaek/tolato/server/internal/model"
)

// maxTrackedClients bounds a limiter's memory. Its routes are public, and an
// IPv6 block or a forged X-Forwarded-For gives one caller any number of
// addresses.
const maxTrackedClients = 10_000

// limiter counts requests per client in fixed windows.
type limiter struct {
	max    int
	window time.Duration

	mu     sync.Mutex
	start  time.Time
	counts map[string]int
}

// allow counts one request and reports whether it may proceed, or else how long
// until the window ends. Once maxTrackedClients have been seen in a window,
// clients not among them are refused until the next: letting them through
// uncounted would turn the limit off for whoever fills the table.
func (l *limiter) allow(client string, now time.Time) (ok bool, retry time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.counts == nil || now.Sub(l.start) >= l.window {
		l.start = now
		l.counts = make(map[string]int) // clear() would keep the old one's memory
	}
	n, known := l.counts[client]
	if n >= l.max || (!known && len(l.counts) >= maxTrackedClients) {
		return false, l.window - now.Sub(l.start)
	}
	l.counts[client] = n + 1
	return true, 0
}

// RateLimit allows each client address max requests per window, counted
// together over all the routes the returned handler is mounted on. The counts
// are per process.
func RateLimit(max int, window time.Duration) gin.HandlerFunc {
	return RateLimitBy(max, window, func(c *gin.Context) string { return clientNetwork(c.ClientIP()) })
}

// RateLimitBy is RateLimit for clients told apart by key, such as CurrentUserID
// on a route behind JWTAuth.
func RateLimitBy(max int, window time.Duration, key func(*gin.Context) string) gin.HandlerFunc {
	l := &limiter{max: max, window: window}
	return func(c *gin.Context) {
		if ok, retry := l.allow(key(c), time.Now()); !ok {
			TooManyRequests(c, "rate_limited", "too many attempts, try again later", retry)
			return
		}
		c.Next()
	}
}

// TooManyRequests aborts with 429, saying when to come back in both the
// Retry-After header and the body.
func TooManyRequests(c *gin.Context, code, message string, retry time.Duration) {
	seconds := max(int((retry+time.Second-1)/time.Second), 1)
	c.Header("Retry-After", strconv.Itoa(seconds))
	c.AbortWithStatusJSON(http.StatusTooManyRequests, struct {
		model.ErrorResponse
		RetryAfter int `json:"retry_after"`
	}{model.ErrorResponse{Error: code, Message: message}, seconds})
}

// clientNetwork groups IPv6 clients by /64, the least one subscriber gets, and
// gives an IPv4 client the same name however its address is written.
func clientNetwork(ip string) string {
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return ip
	}
	addr = addr.Unmap()
	if addr.Is4() {
		return addr.String()
	}
	return netip.PrefixFrom(addr.WithZone(""), 64).Masked().String()
}
