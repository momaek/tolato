package main

import (
	"context"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// get performs a callback request the way the browser would.
func get(t *testing.T, rawURL string) int {
	t.Helper()
	resp, err := http.Get(rawURL)
	if err != nil {
		t.Fatalf("GET %s: %v", rawURL, err)
	}
	defer resp.Body.Close()
	return resp.StatusCode
}

func listen(t *testing.T) (net.Listener, string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	return ln, fmt.Sprintf("http://127.0.0.1:%d/callback", ln.Addr().(*net.TCPAddr).Port)
}

// The loopback port is open to anything running on the machine, so a callback
// that does not carry our state must not be able to feed us a code — and must
// not end the wait, either, or a hostile local page could cancel a login.
func TestAwaitCallbackIgnoresWrongState(t *testing.T) {
	ln, base := listen(t)

	type out struct {
		code string
		err  error
	}
	done := make(chan out, 1)
	go func() {
		code, err := awaitCallback(ln, "the-real-state")
		done <- out{code, err}
	}()

	if got := get(t, base+"?state=guessed&code=attacker-code"); got != http.StatusBadRequest {
		t.Errorf("forged callback got %d, want %d", got, http.StatusBadRequest)
	}

	select {
	case res := <-done:
		t.Fatalf("forged callback ended the wait: code=%q err=%v", res.code, res.err)
	case <-time.After(200 * time.Millisecond):
	}

	// The genuine browser still gets through afterwards.
	if got := get(t, base+"?state=the-real-state&code=real-code"); got != http.StatusOK {
		t.Errorf("genuine callback got %d, want 200", got)
	}

	select {
	case res := <-done:
		if res.err != nil {
			t.Fatalf("genuine callback errored: %v", res.err)
		}
		if res.code != "real-code" {
			t.Errorf("code = %q, want %q", res.code, "real-code")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("genuine callback did not complete the wait")
	}
}

// Cancelling in the browser should surface as a prompt error, not a three
// minute wait for a code that is never coming.
func TestAwaitCallbackReportsDenial(t *testing.T) {
	ln, base := listen(t)

	done := make(chan error, 1)
	go func() {
		_, err := awaitCallback(ln, "s")
		done <- err
	}()

	get(t, base+"?state=s&error=access_denied")

	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "denied") {
			t.Fatalf("err = %v, want an authorization-denied error", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("denial did not end the wait")
	}
}

func TestResolveServerURLPrecedence(t *testing.T) {
	t.Setenv("TOLATO_PROFILE", "")
	saved := &configFile{
		Current:  "personal",
		Profiles: map[string]Config{"personal": {URL: "https://from-config.example.com"}},
	}

	t.Setenv("TOLATO_URL", "https://from-env.example.com")
	if got, _ := resolveServerURL(saved, "", "https://from-flag.example.com"); got != "https://from-flag.example.com" {
		t.Errorf("flag should win, got %q", got)
	}
	if got, _ := resolveServerURL(saved, "", ""); got != "https://from-env.example.com" {
		t.Errorf("env should win over config, got %q", got)
	}

	t.Setenv("TOLATO_URL", "")
	if got, _ := resolveServerURL(saved, "", ""); got != "https://from-config.example.com" {
		t.Errorf("config should supply the URL, got %q", got)
	}
	if _, err := resolveServerURL(&configFile{}, "", ""); err == nil {
		t.Error("want an error when nothing supplies a URL")
	}

	// Naming a profile that does not exist is how a second deployment is added,
	// so it must not error here — it just has no URL of its own to fall back on.
	if _, err := resolveServerURL(saved, "work", ""); err == nil {
		t.Error("unknown profile with no --url should report the missing URL, not succeed")
	}
	if got, _ := resolveServerURL(saved, "work", "https://tolato.corp.com"); got != "https://tolato.corp.com" {
		t.Errorf("--url should serve a not-yet-existing profile, got %q", got)
	}

	// Trailing slashes would double up when paths are appended.
	t.Setenv("TOLATO_URL", "https://x.example.com/")
	if got, _ := resolveServerURL(saved, "", ""); got != "https://x.example.com" {
		t.Errorf("trailing slash not trimmed: %q", got)
	}
}

// The file holds API keys, so its mode is part of the contract.
func TestWriteConfigFileIsPrivate(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nested", "config.yaml")
	t.Setenv("TOLATO_CONFIG", path)

	want := Config{URL: "https://tolato.example.com", APIKey: "tlat_secret"}
	file := &configFile{Current: "default"}
	file.set("default", want)
	if err := writeConfigFile(file); err != nil {
		t.Fatalf("writeConfigFile: %v", err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if perm := info.Mode().Perm(); perm != fs.FileMode(0o600) {
		t.Errorf("mode = %v, want 0600", perm)
	}

	got, err := readConfigFile()
	if err != nil {
		t.Fatalf("readConfigFile: %v", err)
	}
	if got.Current != "default" || got.Profiles["default"] != want {
		t.Errorf("round trip = %+v, want profile default = %+v", got, want)
	}

	// No temporary files left behind next to the config.
	entries, _ := os.ReadDir(filepath.Dir(path))
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".config-") {
			t.Errorf("temporary file %q survived the write", e.Name())
		}
	}
}

// The server composes "CLI on <label>", so the label must not say it too.
func TestMachineLabelIsBareIdentity(t *testing.T) {
	got := machineLabel()
	if got == "" {
		t.Fatal("machineLabel() is empty")
	}
	if strings.Contains(strings.ToLower(got), "cli on") {
		t.Errorf("machineLabel() = %q, should not carry the wording the server adds", got)
	}
}

func TestMaskKeyHidesTheSecret(t *testing.T) {
	key := "tlat_0123456789abcdef0123456789abcdef"
	got := maskKey(key)
	if strings.Contains(got, key[12:]) {
		t.Errorf("maskKey(%q) = %q, leaks the tail", key, got)
	}
	if !strings.HasPrefix(got, "tlat_") {
		t.Errorf("maskKey = %q, want a recognisable prefix", got)
	}
}

// The expiry the user picked comes back with the key; servers that predate it
// send none.
func TestExchangeCodeReadsTheExpiry(t *testing.T) {
	reply := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, reply) }))
	defer srv.Close()

	reply = `{"api_key":"tlat_x","name":"CLI","permission":"readonly","expires_at":"2027-01-02T03:04:05Z"}`
	got, err := exchangeCode(context.Background(), srv.URL, "c", "v")
	if err != nil || got.ExpiresAt == nil || !got.ExpiresAt.Equal(time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)) {
		t.Errorf("got %+v, %v", got, err)
	}
	reply = `{"api_key":"tlat_x","name":"CLI","permission":"readonly"}`
	if got, err = exchangeCode(context.Background(), srv.URL, "c", "v"); err != nil || got.ExpiresAt != nil {
		t.Errorf("got %+v, %v", got, err)
	}
}

// Logging out with a key the server no longer accepts because its time was up
// is not a failure: there is nothing left to revoke.
func TestLogoutWithAnExpiredKey(t *testing.T) {
	code := "api_key_expired"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprintf(w, `{"error":%q,"message":"no"}`, code)
	}))
	defer srv.Close()
	t.Setenv("TOLATO_CONFIG", filepath.Join(t.TempDir(), "config.yaml"))
	for _, name := range []string{"TOLATO_PROFILE", "TOLATO_URL", "TOLATO_API_KEY"} {
		t.Setenv(name, "")
	}
	logout := func() (string, error) {
		file := &configFile{Current: "default"}
		file.set("default", Config{URL: srv.URL, APIKey: "tlat_x"})
		if err := writeConfigFile(file); err != nil {
			t.Fatal(err)
		}
		return captureStdout(t, func() error { return runAuthLogout("", nil) })
	}

	out, err := logout()
	if err != nil || !strings.Contains(out, "already expired") {
		t.Errorf("got %q, %v", out, err)
	}
	if file, err := readConfigFile(); err != nil || file.Profiles["default"].APIKey != "" {
		t.Errorf("the key is still there: %+v %v", file, err)
	}
	code = "unauthorized"
	if _, err := logout(); err == nil {
		t.Error("any other refusal must be reported")
	}
}
