package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func captureStdout(t *testing.T, f func() error) (string, error) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = w
	runErr := f()
	os.Stdout = old
	w.Close()
	out, _ := io.ReadAll(r)
	return string(out), runErr
}

func TestNodesAdd(t *testing.T) {
	const script = "#!/bin/bash\ncurl x | bash\n"
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/nodes" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		got = nil
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(Enrollment{Token: "tok", InstallCmd: "curl x | sudo bash", UserData: script})
	}))
	defer srv.Close()
	c := newClient(Config{URL: srv.URL, APIKey: "k"})

	// stdout is exactly the command, so `$(tolato nodes add)` is usable.
	out, err := captureStdout(t, func() error { return runNodes(c, []string{"add"}) })
	if err != nil || out != "curl x | sudo bash\n" {
		t.Errorf("got %q, %v", out, err)
	}
	if len(got) != 1 || got["expires_in"] != float64(86400) {
		t.Errorf("the default should be a one-day token and nothing else: %v", got)
	}

	// cloud-init only recognises a script whose first bytes are the shebang.
	out, err = captureStdout(t, func() error {
		return runNodes(c, []string{"add", "--user-data", "--alias", "web-03", "--group", "AWS Tokyo", "--expires", "1h", "--proxy", "https://gh-proxy.org"})
	})
	if err != nil || out != script {
		t.Errorf("got %q, %v", out, err)
	}
	if got["alias"] != "web-03" || got["group"] != "AWS Tokyo" || got["expires_in"] != float64(3600) || got["proxy"] != "https://gh-proxy.org" {
		t.Errorf("options lost on the way: %v", got)
	}

	if _, err = captureStdout(t, func() error { return runNodes(c, []string{"add", "--expires", "0"}) }); err != nil || len(got) != 0 {
		t.Errorf("--expires 0 should leave the lifetime to the server: %v, %v", got, err)
	}

	got = nil
	for _, args := range [][]string{{"add", "web-03"}, {"add", "--expires", "-1h"}, {"add", "--expires", "1ms"}} {
		if _, err := captureStdout(t, func() error { return runNodes(c, args) }); err == nil || got != nil {
			t.Errorf("%v should be refused before asking for a token", args)
		}
	}
}

func TestNodesAddOnAnOldServer(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	err := runNodes(newClient(Config{URL: srv.URL, APIKey: "k"}), []string{"add"})
	if err == nil || !strings.Contains(err.Error(), "too old") {
		t.Errorf("got %v", err)
	}
}
