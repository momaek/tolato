package middleware

import (
	"bytes"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestAccessLogRedactsCredentials(t *testing.T) {
	var out bytes.Buffer
	log.SetOutput(&out)
	defer log.SetOutput(os.Stderr)

	r := gin.New()
	r.Use(AccessLog(&out), Recovery())
	r.GET("/ws/agent", func(c *gin.Context) { c.Status(http.StatusUnauthorized) })
	r.GET("/panic", func(c *gin.Context) { panic("boom") })

	for _, target := range []string{
		"/ws/agent?node_id=n-1&secret=hunter2",
		"/ws/agent?TOKEN=hunter2",
		"/ws/agent%3Ftoken=hunter2",
		"/panic?api_key=hunter2",
	} {
		req := httptest.NewRequest("GET", target, nil)
		req.Header.Set("Authorization", "Bearer hunter2")
		req.Header.Set("X-Agent-Secret", "hunter2")
		req.Header.Set("Cookie", "session=hunter2")
		r.ServeHTTP(httptest.NewRecorder(), req)
	}

	got := out.String()
	if strings.Contains(got, "hunter2") {
		t.Fatalf("credential reached the log:\n%s", got)
	}
	for _, want := range []string{"node_id=n-1&secret=<redacted>", "TOKEN=<redacted>", "401", "panic: boom", "accesslog_test.go"} {
		if !strings.Contains(got, want) {
			t.Errorf("log lacks %q:\n%s", want, got)
		}
	}
}
