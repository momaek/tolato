package redact

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"
)

func TestQuery(t *testing.T) {
	for in, want := range map[string]string{
		"":                                   "",
		"page=1&keyword=df":                  "page=1&keyword=df",
		"node_id=n1&secret=hunter2":          "node_id=n1&secret=<redacted>",
		"SECRET=hunter2&Token=hunter2":       "SECRET=<redacted>&Token=<redacted>",
		"api_key=hunter2&access_token=a":     "api_key=<redacted>&access_token=<redacted>",
		"code=hunter2&state=hunter2&x=1":     "code=<redacted>&state=<redacted>&x=1",
		"country_code=JP&status=online":      "country_code=JP&status=online",
		"%73ecret=hunter2":                   "%73ecret=<redacted>",
		"%zz=hunter2":                        "%zz=<redacted>",
		"token=hunter2?hunter2;hunter2&p=1":  "token=<redacted>&p=1",
		"a=1;token=hunter2&b=2":              "a=1;token=<redacted>&b=2",
		"x?secret=hunter2":                   "x?secret=<redacted>",
		"metadata.client_secret=hunter2&a=b": "metadata.client_secret=<redacted>&a=b",
	} {
		if got := Query(in); got != want {
			t.Errorf("Query(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestURL(t *testing.T) {
	got := URL("https://user:hunter2@example.com/db.mmdb?license_key=hunter2&v=1#hunter2")
	if strings.Contains(got, "hunter2") || !strings.Contains(got, "example.com/db.mmdb") || !strings.Contains(got, "v=1") {
		t.Errorf("got %q", got)
	}
}

func TestError(t *testing.T) {
	inner := &url.Error{Op: "Post", URL: "https://api.example.com/bothunter2/send?access_token=hunter3", Err: errors.New("dial tcp: refused")}
	got := Error(fmt.Errorf("send: %w", inner))
	if got != "send: Post https://api.example.com: dial tcp: refused" {
		t.Errorf("got %q", got)
	}
	got = Error(errors.New(`proxy "http://u:hunter2@proxy" says hunter+3`), "hunter 3", "hunter+3", "")
	if strings.Contains(got, "hunter") {
		t.Errorf("got %q", got)
	}
	if Error(nil) != "" {
		t.Error("nil error must render empty")
	}
}

func TestJSON(t *testing.T) {
	got := JSON(map[string]any{
		"code": float64(40013), "msg": "bad app",
		"data": []any{map[string]any{"access_token": "hunter2"}},
	})
	if strings.Contains(got, "hunter2") || !strings.Contains(got, "40013") || !strings.Contains(got, "bad app") {
		t.Errorf("got %s", got)
	}
}
