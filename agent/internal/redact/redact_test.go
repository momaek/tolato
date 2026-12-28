package redact

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"
)

func TestURL(t *testing.T) {
	for in, want := range map[string]string{
		"wss://t.example.com/ws/agent?node_id=n&secret=hunter2": "wss://t.example.com/ws/agent",
		"wss://u:hunter2@t.example.com/ws/agent#hunter2":        "wss://t.example.com/ws/agent",
		"ws://[bad/hunter2": "<invalid url>",
	} {
		if got := URL(in); got != want {
			t.Errorf("URL(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestError(t *testing.T) {
	_, parseErr := url.Parse("ws://host:bad/?secret=hunter2")
	for _, err := range []error{
		fmt.Errorf("download: %w", &url.Error{Op: "Get", URL: "https://cdn.example.com/a?sig=hunter2", Err: errors.New("EOF")}),
		fmt.Errorf("dial: %w", parseErr),
		errors.New(`invalid proxy address "http://user:hunter2@proxy:3128"`),
		errors.New("server said hunter2+x and hunter2%2Bx"),
	} {
		if got := Error(err, "", "hunter2+x"); strings.Contains(got, "hunter2") {
			t.Errorf("leaked: %q", got)
		}
	}
	if got := Error(&url.Error{Op: "Get", URL: "https://cdn.example.com/a?sig=x", Err: errors.New("EOF")}); got != "Get https://cdn.example.com/a: EOF" {
		t.Errorf("got %q", got)
	}
}
