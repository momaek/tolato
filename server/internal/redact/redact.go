// Package redact keeps credentials out of logs and error messages.
package redact

import (
	"encoding/json"
	"errors"
	"net/url"
	"regexp"
	"strings"
)

// Mark replaces every redacted value.
const Mark = "<redacted>"

// sensitiveParts mark a parameter name as a credential wherever they occur in
// it; sensitiveNames only when they are the whole name, because "code" or "key"
// inside a longer word (country_code, keyword) is harmless. Both are compared
// lowercased with punctuation removed, so api_key, Api-Key and apiKey agree.
var (
	sensitiveParts = []string{
		"secret", "token", "passw", "passphrase", "apikey", "accesskey", "privatekey",
		"licensekey", "credential", "authorization", "signature", "cookie", "jwt", "verifier",
	}
	sensitiveNames = map[string]bool{
		"code": true, "state": true, "nonce": true, "key": true, "auth": true, "sig": true, "pwd": true,
	}
)

// SensitiveKey reports whether a parameter, header or JSON field of this name
// is assumed to hold a credential.
func SensitiveKey(name string) bool {
	n := strings.Map(func(r rune) rune {
		switch {
		case r >= 'A' && r <= 'Z':
			return r + 'a' - 'A'
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			return r
		}
		return -1
	}, name)
	if sensitiveNames[n] {
		return true
	}
	for _, p := range sensitiveParts {
		if strings.Contains(n, p) {
			return true
		}
	}
	return false
}

// Query redacts the sensitive values of a raw URL query. It works on the raw
// text rather than on url.Values so that a query the parser would reject still
// comes out clean, and in its original order.
func Query(raw string) string {
	pairs := strings.Split(raw, "&")
	for i, pair := range pairs {
		// '?' and ';' don't separate parameters, but a client that thinks they
		// do can hide a sensitive name behind them. Everything after such a
		// name is dropped: a value may legally contain either character.
		for start := 0; start < len(pair); {
			segment := pair[start:]
			next := len(pair)
			if j := strings.IndexAny(segment, "?;"); j >= 0 {
				segment, next = segment[:j], start+j+1
			}
			if key, _, ok := strings.Cut(segment, "="); ok {
				if name, err := url.QueryUnescape(key); err != nil || SensitiveKey(name) {
					pairs[i] = pair[:start] + key + "=" + Mark
					break
				}
			}
			start = next
		}
	}
	return strings.Join(pairs, "&")
}

// URL renders a URL for a log line: no userinfo, no fragment, sensitive query
// values redacted.
func URL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "<invalid url>"
	}
	u.User, u.Fragment, u.RawFragment = nil, "", ""
	u.RawQuery = Query(u.RawQuery)
	return u.String()
}

// userinfo matches the credentials of a URL quoted inside free text.
var userinfo = regexp.MustCompile(`://[^/\s"@]+@`)

// Text removes known secret values, and the credentials of any URL, from s.
func Text(s string, secrets ...string) string {
	for _, v := range secrets {
		if v == "" {
			continue
		}
		s = strings.ReplaceAll(s, v, Mark)
		s = strings.ReplaceAll(s, url.QueryEscape(v), Mark)
		s = strings.ReplaceAll(s, url.PathEscape(v), Mark)
	}
	return userinfo.ReplaceAllString(s, "://"+Mark+"@")
}

// Error renders err without credentials. net/http wraps every failure in a
// *url.Error that quotes the full URL; webhooks carry their token in the path
// as well as in the query, so only the scheme and host of it are kept.
func Error(err error, secrets ...string) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	var ue *url.Error
	if errors.As(err, &ue) {
		host := "<url>"
		if u, perr := url.Parse(ue.URL); perr == nil && u.Host != "" {
			host = u.Scheme + "://" + u.Host
		}
		clean := ue.Op + " " + host + ": " + Error(ue.Err, secrets...)
		if inner := ue.Error(); strings.Contains(msg, inner) {
			msg = strings.ReplaceAll(msg, inner, clean)
		} else {
			msg = clean
		}
	}
	return Text(msg, secrets...)
}

// JSON renders a decoded JSON value with the values of sensitive fields
// redacted.
func JSON(v any) string {
	b, err := json.Marshal(redactJSON(v))
	if err != nil {
		return Mark
	}
	return string(b)
}

func redactJSON(v any) any {
	switch v := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, item := range v {
			// Only strings: numeric fields such as {"code": 40013} are error
			// codes, which are the point of quoting the response.
			if s, ok := item.(string); ok && s != "" && SensitiveKey(k) {
				item = Mark
			}
			out[k] = redactJSON(item)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = redactJSON(item)
		}
		return out
	}
	return v
}
