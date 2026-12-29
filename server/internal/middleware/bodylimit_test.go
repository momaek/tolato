package middleware

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestBodyLimit(t *testing.T) {
	r := gin.New()
	r.Use(BodyLimit(10, map[string]int64{"/big/:id": 100}))
	read := func(c *gin.Context) {
		b, err := io.ReadAll(c.Request.Body)
		if err != nil {
			c.String(http.StatusBadRequest, "%v", err)
			return
		}
		c.String(http.StatusOK, "%d", len(b))
	}
	r.POST("/small", read)
	r.POST("/big/:id", read)

	for _, tc := range []struct {
		name, path string
		size       int
		chunked    bool // no Content-Length, so only reading can tell
		want       int
	}{
		{"at the limit", "/small", 10, false, 200},
		{"declared too large", "/small", 11, false, 413},
		{"undeclared at the limit", "/small", 10, true, 200},
		{"undeclared too large", "/small", 11, true, 400},
		{"route with its own limit", "/big/1", 100, false, 200},
		{"over the route's own limit", "/big/1", 101, false, 413},
		{"unknown path", "/nope", 11, false, 413},
	} {
		req := httptest.NewRequest("POST", tc.path, strings.NewReader(strings.Repeat("x", tc.size)))
		if tc.chunked {
			req.ContentLength = -1
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != tc.want {
			t.Errorf("%s: status %d, want %d", tc.name, w.Code, tc.want)
		}
	}
}
