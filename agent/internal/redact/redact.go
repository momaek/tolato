// Package redact keeps the agent's credentials out of its logs and out of the
// errors it reports to the server.
package redact

import (
	"errors"
	"net/url"
	"regexp"
	"strings"
)

const mark = "<redacted>"

// userinfo matches the credentials of a URL quoted inside free text, such as
// the proxy address in a malformed-proxy error.
var userinfo = regexp.MustCompile(`://[^/\s"@]+@`)

// URL reduces a URL to scheme, host and path. Credentials live in the parts it
// drops: userinfo and query (a presigned download link, for example).
func URL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "<invalid url>"
	}
	return (&url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path}).String()
}

// Text removes known secret values, and the credentials of any URL, from s.
func Text(s string, secrets ...string) string {
	for _, v := range secrets {
		if v == "" {
			continue
		}
		s = strings.ReplaceAll(s, v, mark)
		s = strings.ReplaceAll(s, url.QueryEscape(v), mark)
	}
	return userinfo.ReplaceAllString(s, "://"+mark+"@")
}

// Error renders err without credentials. net/http and net/url quote the whole
// URL in their errors; it is reduced as by URL.
func Error(err error, secrets ...string) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	var ue *url.Error
	if errors.As(err, &ue) {
		clean := ue.Op + " " + URL(ue.URL) + ": " + Error(ue.Err, secrets...)
		if inner := ue.Error(); strings.Contains(msg, inner) {
			msg = strings.ReplaceAll(msg, inner, clean)
		} else {
			msg = clean
		}
	}
	return Text(msg, secrets...)
}
