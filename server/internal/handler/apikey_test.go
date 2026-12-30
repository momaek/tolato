package handler

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/momaek/tolato/server/internal/middleware"
	"github.com/momaek/tolato/server/internal/model"
	"github.com/momaek/tolato/server/internal/store"
)

const day = 24 * time.Hour

func TestAPIKeyExpiresOnTheDot(t *testing.T) {
	at := time.Now()
	k := &model.APIKey{ExpiresAt: &at}
	if k.Expired(at.Add(-time.Nanosecond)) || !k.Expired(at) || !k.Expired(at.Add(time.Nanosecond)) {
		t.Error("a key must work right up to its expiry and not at it")
	}
	if (&model.APIKey{}).Expired(at) {
		t.Error("a key from before keys had to expire must keep working")
	}
}

type issuedKey struct {
	Key       string    `json:"key"`
	APIKey    string    `json:"api_key"`
	ExpiresAt time.Time `json:"expires_at"`
}

func (r totpReply) key(t *testing.T, days int) string {
	t.Helper()
	var k issuedKey
	if err := json.Unmarshal([]byte(r.raw), &k); err != nil {
		t.Fatal(err)
	}
	want := time.Now().Add(time.Duration(days) * day)
	if d := want.Sub(k.ExpiresAt); d < -5*time.Second || d > time.Minute {
		t.Errorf("a %d-day key expires at %s", days, k.ExpiresAt)
	}
	return k.Key + k.APIKey // each endpoint fills in one of them
}

func TestAPIKey_MustBeGivenAnExpiry(t *testing.T) {
	s := newTOTPServer(t)
	_, token, _ := s.enrolled("bob")
	verifier := "a-verifier-that-never-leaves-the-cli-process"
	sum := sha256.Sum256([]byte(verifier))
	// The two ways to ask for a key, given how long it should live.
	create := func(extra gin.H) totpReply {
		body := gin.H{"name": "n", "permission": model.APIKeyReadonly}
		for k, v := range extra {
			body[k] = v
		}
		return s.call("POST", "/api/api-keys", token, body)
	}
	authorize := func(extra gin.H) totpReply {
		body := gin.H{"redirect_uri": "http://127.0.0.1:5000/callback", "code_challenge": base64.RawURLEncoding.EncodeToString(sum[:])}
		for k, v := range extra {
			body[k] = v
		}
		return s.call("POST", "/api/auth/cli/authorize", token, body)
	}
	exchange := func(code string) totpReply {
		return s.call("POST", "/api/auth/cli/exchange", "", gin.H{"code": code, "code_verifier": verifier})
	}

	for _, ask := range []func(gin.H) totpReply{create, authorize} {
		for _, extra := range []gin.H{
			{}, {"expires_in_days": nil}, {"expires_in_days": 0}, {"expires_in_days": -1}, {"expires_in_days": 366},
			{"expires_in_days": 1 << 40}, {"expires_at": time.Now().Add(-day)}, {"expires_at": time.Now().Add(day)},
		} {
			ask(extra).want(t, 400, "invalid_expiry")
		}
		for _, bad := range []any{"never", 1.5, true} {
			ask(gin.H{"expires_in_days": bad}).want(t, 400, "invalid_request")
		}
	}
	// An approval that lost its expiry on the server can't be collected either.
	code := authorize(gin.H{"expires_in_days": 30}).want(t, 200, "").Code
	cliAuth.Lock()
	p := cliAuth.codes[code]
	p.keyDays = 0
	cliAuth.codes[code] = p
	cliAuth.Unlock()
	exchange(code).want(t, 400, "invalid_expiry")

	now := time.Now()
	past, far := now, now.Add(366*day)
	for _, at := range []*time.Time{nil, &past, &far} {
		if err := store.CreateAPIKey(&model.APIKey{ID: "x", Name: "x", KeyHash: "x", ExpiresAt: at}, &model.AuditLog{}); !errors.Is(err, store.ErrAPIKeyExpiry) {
			t.Errorf("stored a key expiring at %v: %v", at, err)
		}
	}
	var n int64
	if store.DB.Model(&model.APIKey{}).Count(&n); n != 0 {
		t.Fatalf("%d keys exist after nothing but refusals", n)
	}

	for _, days := range []int{1, 7, 30, 90, 180, 365} {
		key := create(gin.H{"expires_in_days": days}).want(t, 201, "").key(t, days)
		s.call("GET", "/api/v1/nodes", key, nil).want(t, 200, "")

		code := authorize(gin.H{"expires_in_days": days}).want(t, 200, "").Code
		key = exchange(code).want(t, 200, "").key(t, days)
		s.call("GET", "/api/v1/nodes", key, nil).want(t, 200, "")
	}
	if store.DB.Model(&model.APIKey{}).Where("expires_at IS NULL").Count(&n); n != 0 {
		t.Errorf("%d keys never expire", n)
	}
}

func TestAPIKey_ExpiredIsRefusedEverywhere(t *testing.T) {
	s := newTOTPServer(t)
	srv := httptest.NewServer(s.router)
	defer srv.Close()
	_, token, _ := s.enrolled("bob")
	key := s.call("POST", "/api/api-keys", token, gin.H{"name": "n", "permission": model.APIKeyWritable, "expires_in_days": 7}).
		want(t, 201, "").key(t, 7)
	s.call("GET", "/api/v1/nodes", key, nil).want(t, 200, "")

	set := func(column string, value any) {
		t.Helper()
		if err := store.DB.Model(&model.APIKey{}).Where("key_hash = ?", middleware.HashAPIKey(key)).Update(column, value).Error; err != nil {
			t.Fatal(err)
		}
	}
	set("expires_at", time.Now().Add(-time.Second))
	for _, r := range []struct{ method, path string }{
		{"GET", "/api/v1/nodes"}, {"GET", "/api/v1/metrics"}, {"GET", "/api/v1/nodes/n"}, {"POST", "/api/v1/nodes"},
		{"POST", "/api/v1/nodes/n/execute"}, {"POST", "/api/v1/nodes/n/files"}, {"DELETE", "/api/v1/auth/key"},
	} {
		s.call(r.method, r.path, key, gin.H{}).want(t, 401, "api_key_expired")
	}
	for _, path := range []string{"/ws/chat", "/ws/terminal"} {
		if _, typ := s.dial(srv, path, key); typ == "auth_ok" {
			t.Errorf("%s accepted an expired key", path)
		}
	}
	list := func() []APIKeyListItem {
		t.Helper()
		var items []APIKeyListItem
		if err := json.Unmarshal([]byte(s.call("GET", "/api/api-keys", token, nil).raw), &items); err != nil || len(items) != 1 {
			t.Fatalf("list: %v %v", items, err)
		}
		return items
	}
	if k := list()[0]; k.Status != "expired" || k.ExpiresAt == nil {
		t.Errorf("listed as %+v", k)
	}

	// Revoked says revoked, expired or not.
	set("status", "revoked")
	s.call("GET", "/api/v1/nodes", key, nil).want(t, 401, "unauthorized")
	if k := list()[0]; k.Status != "revoked" {
		t.Errorf("listed as %+v", k)
	}
}

// Keys from the previous release have no expiry. They survive the upgrade, and
// the list shows them for what they are.
func TestAPIKey_OldKeysSurviveTheUpgrade(t *testing.T) {
	s := newTOTPServer(t)
	_, token, _ := s.enrolled("bob")
	if err := store.DB.Exec("ALTER TABLE api_keys DROP COLUMN expires_at").Error; err != nil {
		t.Fatal(err)
	}
	if err := store.DB.Exec("INSERT INTO api_keys (id, name, owner_user_id, key_hash, permission, status) VALUES ('old', 'old', 'u-bob', ?, 'readonly', 'active')",
		middleware.HashAPIKey("tlat_old")).Error; err != nil {
		t.Fatal(err)
	}
	for range 2 { // the second start must be a no-op
		if sqlDB, err := store.DB.DB(); err == nil {
			sqlDB.Close()
		}
		if err := store.InitDB(s.dsn); err != nil {
			t.Fatal(err)
		}
	}
	s.call("GET", "/api/v1/nodes", "tlat_old", nil).want(t, 200, "")
	var items []APIKeyListItem
	r := s.call("GET", "/api/api-keys", token, nil).want(t, 200, "")
	if err := json.Unmarshal([]byte(r.raw), &items); err != nil || len(items) != 1 || items[0].Status != "active" || items[0].ExpiresAt != nil {
		t.Errorf("list: %s", r.raw)
	}
}
