package middleware

import (
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func TestRateLimit(t *testing.T) {
	const window = 200 * time.Millisecond
	r := gin.New()
	limit := RateLimit(2, window)
	r.GET("/a", limit, func(c *gin.Context) { c.Status(204) })
	r.GET("/b", limit, func(c *gin.Context) { c.Status(204) })
	get := func(path, addr string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		req := httptest.NewRequest("GET", path, nil)
		req.RemoteAddr = addr
		r.ServeHTTP(w, req)
		return w
	}
	want := func(path, addr string, code int) *httptest.ResponseRecorder {
		t.Helper()
		w := get(path, addr)
		if w.Code != code {
			t.Errorf("%s from %s: got %d, want %d", path, addr, w.Code, code)
		}
		return w
	}
	want("/a", "192.0.2.1:1", 204)
	want("/b", "192.0.2.1:2", 204)
	if w := want("/a", "192.0.2.1:3", 429); w.Header().Get("Retry-After") != "1" {
		t.Errorf("Retry-After = %q", w.Header().Get("Retry-After"))
	}
	want("/a", "192.0.2.2:1", 204)
	// One IPv6 subscriber has a whole /64 to pick addresses from.
	want("/a", "[2001:db8::1]:1", 204)
	want("/a", "[2001:db8::2]:1", 204)
	want("/a", "[2001:db8::3]:1", 429)
	want("/a", "[2001:db8:0:1::1]:1", 204)
	time.Sleep(window)
	want("/a", "192.0.2.1:4", 204)
}
