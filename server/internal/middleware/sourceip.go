package middleware

import (
	"net/netip"
	"strings"

	"github.com/gin-gonic/gin"
)

const headerForwardedFor = "X-Forwarded-For"

// JoinForwardedFor merges repeated X-Forwarded-For headers into one, in order.
// Some proxies append theirs as a header of its own, and gin reads only the
// first, which is then whatever the client sent. Must run before anything that
// asks for the client's address.
func JoinForwardedFor() gin.HandlerFunc {
	return func(c *gin.Context) {
		if v := c.Request.Header.Values(headerForwardedFor); len(v) > 1 {
			c.Request.Header.Set(headerForwardedFor, strings.Join(v, ", "))
		}
	}
}

// SourceIP returns the address the request came from, for the audit log: always
// a well-formed IP address in its canonical form, or empty. A forwarded address
// counts only if one of the engine's trusted proxies vouches for it.
func SourceIP(c *gin.Context) string {
	for _, s := range []string{c.ClientIP(), c.RemoteIP()} {
		if addr, err := netip.ParseAddr(s); err == nil {
			return addr.Unmap().WithZone("").String()
		}
	}
	return ""
}
