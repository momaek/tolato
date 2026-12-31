package middleware

import (
	"net/http/httptest"
	"reflect"
	"strconv"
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

func TestLimiterMemoryIsBounded(t *testing.T) {
	l := &limiter{max: 2, window: time.Minute}
	now := time.Unix(1_800_000_000, 0)
	allow := func(client string, want bool) {
		t.Helper()
		if ok, retry := l.allow(client, now); ok != want || (!ok && (retry <= 0 || retry > time.Minute)) {
			t.Fatalf("%s: allowed=%v retry=%s, want allowed=%v", client, ok, retry, want)
		}
	}
	allow("early", true)
	for i := range maxTrackedClients - 1 {
		allow(strconv.Itoa(i), true)
	}
	for i := range 1000 {
		allow("late-"+strconv.Itoa(i), false)
	}
	if len(l.counts) != maxTrackedClients {
		t.Errorf("tracking %d clients, want %d", len(l.counts), maxTrackedClients)
	}
	allow("early", true) // those already counted keep their allowance
	allow("early", false)

	full := reflect.ValueOf(l.counts).Pointer()
	now = now.Add(time.Minute)
	allow("late-0", true)
	if len(l.counts) != 1 || reflect.ValueOf(l.counts).Pointer() == full {
		t.Errorf("the full table outlived its window: %d entries, same map: %v",
			len(l.counts), reflect.ValueOf(l.counts).Pointer() == full)
	}
}

func TestClientNetwork(t *testing.T) {
	for in, want := range map[string]string{
		"192.0.2.1":          "192.0.2.1",
		"::ffff:192.0.2.1":   "192.0.2.1",
		"::ffff:c000:201":    "192.0.2.1",
		"2001:db8:0:1::5":    "2001:db8:0:1::/64",
		"2001:db8:0:1:9::":   "2001:db8:0:1::/64",
		"fe80::1%eth0":       "fe80::/64",
		"":                   "",
		"not an address at ": "not an address at ",
	} {
		if got := clientNetwork(in); got != want {
			t.Errorf("clientNetwork(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRateLimitByUser(t *testing.T) {
	r := gin.New()
	user := func(c *gin.Context) string { return c.GetHeader("X-User") }
	r.GET("/", RateLimitBy(2, time.Minute, user), func(c *gin.Context) { c.Status(204) })
	for i, tc := range []struct {
		user string
		code int
	}{{"a", 204}, {"a", 204}, {"a", 429}, {"b", 204}} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest("GET", "/", nil)
		req.RemoteAddr = "192.0.2." + strconv.Itoa(i+1) + ":1"
		req.Header.Set("X-User", tc.user)
		r.ServeHTTP(w, req)
		if w.Code != tc.code {
			t.Errorf("request %d by %s: got %d, want %d", i+1, tc.user, w.Code, tc.code)
		}
	}
}
