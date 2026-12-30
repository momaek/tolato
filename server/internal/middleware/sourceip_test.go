package middleware

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestSourceIP(t *testing.T) {
	r := gin.New()
	r.Use(JoinForwardedFor())
	if err := r.SetTrustedProxies([]string{"127.0.0.1", "::1", "10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16"}); err != nil {
		t.Fatal(err)
	}
	r.GET("/", func(c *gin.Context) { c.String(200, SourceIP(c)) })

	for _, tc := range []struct {
		name, remote string
		forwarded    []string
		realIP, want string
	}{
		{name: "direct", remote: "203.0.113.7:4242", want: "203.0.113.7"},
		{name: "direct, forged", remote: "203.0.113.7:1", forwarded: []string{"198.51.100.1"}, realIP: "198.51.100.2", want: "203.0.113.7"},
		{name: "direct IPv6, forged", remote: "[2001:db8::7]:1", forwarded: []string{"127.0.0.1"}, want: "2001:db8::7"},
		{name: "proxied", remote: "127.0.0.1:1", forwarded: []string{"203.0.113.7"}, want: "203.0.113.7"},
		{name: "proxied from the docker bridge", remote: "172.22.0.1:1", forwarded: []string{"203.0.113.7"}, want: "203.0.113.7"},
		{name: "two proxies", remote: "10.0.0.2:1", forwarded: []string{"203.0.113.7, 10.0.0.1"}, want: "203.0.113.7"},
		{name: "proxied, client forged a prefix", remote: "127.0.0.1:1", forwarded: []string{"198.51.100.1, 203.0.113.7"}, want: "203.0.113.7"},
		{name: "proxied, client forged a private prefix", remote: "127.0.0.1:1", forwarded: []string{"10.0.0.9, 203.0.113.7"}, want: "203.0.113.7"},
		{name: "proxy adds a header of its own", remote: "127.0.0.1:1", forwarded: []string{"198.51.100.1", "203.0.113.7"}, want: "203.0.113.7"},
		{name: "IPv4-mapped peer", remote: "[::ffff:203.0.113.7]:1", want: "203.0.113.7"},
		{name: "IPv4-mapped peer is still not a proxy", remote: "[::ffff:203.0.113.7]:1", forwarded: []string{"198.51.100.1"}, want: "203.0.113.7"},
		{name: "IPv4-mapped proxy and client", remote: "[::ffff:127.0.0.1]:1", forwarded: []string{"::ffff:203.0.113.7"}, want: "203.0.113.7"},
		{name: "IPv6 is canonical", remote: "[::1]:1", forwarded: []string{"2001:DB8:0:0:0:0:0:7"}, want: "2001:db8::7"},
		{name: "zone dropped", remote: "[fe80::1%eth0]:1", want: "fe80::1"},
		{name: "not an address", remote: "127.0.0.1:1", forwarded: []string{"<script>alert(1)</script>"}, want: "127.0.0.1"},
		{name: "line break", remote: "127.0.0.1:1", forwarded: []string{"203.0.113.7\r\nX: y"}, want: "127.0.0.1"},
		{name: "address with a port", remote: "127.0.0.1:1", forwarded: []string{"203.0.113.7:80"}, want: "127.0.0.1"},
		{name: "address with a zone", remote: "127.0.0.1:1", forwarded: []string{"fe80::1%" + strings.Repeat("a", 5000)}, want: "127.0.0.1"},
		{name: "no peer", remote: "@", want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest("GET", "/", nil)
			req.RemoteAddr = tc.remote
			for _, v := range tc.forwarded {
				req.Header.Add("X-Forwarded-For", v)
			}
			if tc.realIP != "" {
				req.Header.Set("X-Real-IP", tc.realIP)
			}
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			if got := w.Body.String(); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}
