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

// RateLimit allows each client address max requests per window, counted
// together over all the routes the returned handler is mounted on. The counts
// are per process.
func RateLimit(max int, window time.Duration) gin.HandlerFunc {
	var (
		mu     sync.Mutex
		start  time.Time
		counts = map[string]int{}
	)
	return func(c *gin.Context) {
		client := clientNetwork(c.ClientIP())
		now := time.Now()

		mu.Lock()
		if now.Sub(start) >= window {
			start = now
			clear(counts) // also keeps the map from growing
		}
		counts[client]++
		over := counts[client] > max
		retry := window - now.Sub(start)
		mu.Unlock()

		if over {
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

// clientNetwork groups IPv6 clients by /64, the least one subscriber gets.
func clientNetwork(ip string) string {
	addr, err := netip.ParseAddr(ip)
	if err != nil || !addr.Is6() || addr.Is4In6() {
		return ip
	}
	return netip.PrefixFrom(addr.WithZone(""), 64).Masked().String()
}
