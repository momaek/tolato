package middleware

import (
	"fmt"
	"io"
	"log"
	"net/http"
	"runtime/debug"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/momaek/tolato/server/internal/redact"
)

// AccessLog writes one line per request to out. It replaces gin.Logger, which
// prints the query string verbatim: agents that predate header authentication
// still carry their node secret there, and the SSO callback its login code.
// Headers are never logged.
func AccessLog(out io.Writer) gin.HandlerFunc {
	return gin.LoggerWithConfig(gin.LoggerConfig{Output: out, Formatter: formatAccessLog})
}

func formatAccessLog(p gin.LogFormatterParams) string {
	path, query, ok := strings.Cut(p.Path, "?")
	if ok {
		path += "?" + redact.Query(query)
	}
	return fmt.Sprintf("[GIN] %s | %3d | %13v | %15s | %-7s %q\n%s",
		p.TimeStamp.Format("2006/01/02 - 15:04:05"), p.StatusCode, p.Latency.Truncate(time.Microsecond),
		p.ClientIP, p.Method, path, p.ErrorMessage)
}

// Recovery turns a panic into a 500 and logs it with its stack. It replaces
// gin.Recovery, which also dumps the request line and every header except
// Authorization.
func Recovery() gin.HandlerFunc {
	return gin.CustomRecoveryWithWriter(nil, func(c *gin.Context, err any) {
		log.Printf("[recovery] %s %s: panic: %v\n%s", c.Request.Method, c.FullPath(), err, debug.Stack())
		c.AbortWithStatus(http.StatusInternalServerError)
	})
}
