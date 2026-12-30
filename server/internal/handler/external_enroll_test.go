package handler

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/momaek/tolato/server/internal/config"
	"github.com/momaek/tolato/server/internal/middleware"
	"github.com/momaek/tolato/server/internal/model"
	"github.com/momaek/tolato/server/internal/node"
	"github.com/momaek/tolato/server/internal/store"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func TestInstallCommands(t *testing.T) {
	cmd, userData := installCommands("https://t.example.com", "https://t.example.com", "tok", "")
	// The web UI rewrites this exact shape when its proxy box is ticked.
	if want := "curl -fsSL https://t.example.com/install.sh | sudo bash -s -- --token tok --server https://t.example.com"; cmd != want {
		t.Errorf("install command\n got %s\nwant %s", cmd, want)
	}
	if !strings.HasPrefix(userData, "#!/bin/bash\n") || strings.Contains(userData, "sudo") {
		t.Errorf("user-data must start with a shebang and not need sudo:\n%s", userData)
	}

	cmd, userData = installCommands("https://t.example.com", "https://t.example.com", "tok", "https://gh-proxy.org")
	for _, s := range []string{cmd, userData} {
		if strings.Contains(s, "t.example.com/install.sh") ||
			!strings.Contains(s, " https://gh-proxy.org/"+githubInstallScript+" | ") ||
			!strings.Contains(s, "TOLATO_DOWNLOAD_BASE=https://gh-proxy.org/"+githubReleases+" bash -s -- --token tok") {
			t.Errorf("proxy not applied:\n%s", s)
		}
	}
	check := exec.Command("bash", "-n")
	check.Stdin = strings.NewReader(userData)
	if out, err := check.CombinedOutput(); err != nil {
		t.Errorf("user-data does not parse: %v\n%s", err, out)
	}
}

func TestNormalizeProxy(t *testing.T) {
	for in, want := range map[string]string{
		"": "", "  ": "",
		"https://gh-proxy.org/": "https://gh-proxy.org",
		"my.proxy:8443/gh":      "https://my.proxy:8443/gh",
	} {
		if got, ok := normalizeProxy(in); !ok || got != want {
			t.Errorf("normalizeProxy(%q) = %q, %v; want %q", in, got, ok, want)
		}
	}
	for _, in := range []string{"https://x.com/;id", "https://x.com/$(id)", "https://x.com/a b", "ftp://x.com", "https://x.com/\nid", "https://x.com\n"} {
		if got, ok := normalizeProxy(in); ok && got != "https://x.com" {
			t.Errorf("normalizeProxy(%q) accepted as %q", in, got)
		}
	}
}

func TestTokenLifetime(t *testing.T) {
	for _, c := range []struct{ configured, requested, want time.Duration }{
		{0, 0, 0},
		{0, time.Hour, time.Hour},
		{time.Hour, 0, time.Hour},
		{24 * time.Hour, time.Hour, time.Hour},
		{time.Hour, 24 * time.Hour, time.Hour}, // never past what the admin configured
	} {
		if got := tokenLifetime(c.configured, c.requested); got != c.want {
			t.Errorf("tokenLifetime(%v, %v) = %v, want %v", c.configured, c.requested, got, c.want)
		}
	}
}

func TestExternalEnrollNode(t *testing.T) {
	dsn := os.Getenv("TOLATO_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set TOLATO_TEST_POSTGRES_DSN to a disposable PostgreSQL database")
	}
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, _ := db.DB()
	defer sqlDB.Close()
	tx := db.Begin()
	if tx.Error != nil {
		t.Fatal(tx.Error)
	}
	old := store.DB
	store.DB = tx
	defer func() { tx.Rollback(); store.DB = old }()
	if err := tx.AutoMigrate(&model.User{}, &model.APIKey{}, &model.NodeGroup{}, &model.RegistrationToken{}, &model.AuditLog{}); err != nil {
		t.Fatal(err)
	}
	create := func(v any) {
		t.Helper()
		if err := tx.Create(v).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, role := range []string{model.RoleAdmin, model.RoleMember} {
		create(&model.User{ID: "e-" + role, Username: "e-" + role, Role: role})
		for _, p := range []string{model.APIKeyReadonly, model.APIKeyWritable} {
			name := "e-" + role + "-" + p
			create(&model.APIKey{ID: name, Name: name, OwnerUserID: "e-" + role, KeyHash: middleware.HashAPIKey(name), Permission: p, Status: "active"})
		}
	}
	create(&model.NodeGroup{ID: "e-group", Name: "AWS Tokyo"})

	cfg := &config.Config{}
	cfg.Server.PublicAddress = "https://t.example.com"
	router := SetupRouter(&Deps{Config: cfg, NodeManager: node.NewNodeManager()})
	post := func(key, body string, want int) enrollNodeResponse {
		t.Helper()
		w := httptest.NewRecorder()
		r := httptest.NewRequest("POST", "/api/v1/nodes", strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+key)
		router.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s: want %d got %d: %s", key, body, want, w.Code, w.Body)
		}
		var resp enrollNodeResponse
		_ = json.Unmarshal(w.Body.Bytes(), &resp)
		return resp
	}

	admin := "e-" + model.RoleAdmin + "-" + model.APIKeyWritable
	post("e-"+model.RoleAdmin+"-"+model.APIKeyReadonly, `{}`, 403)
	post("e-"+model.RoleMember+"-"+model.APIKeyWritable, `{}`, 403)
	post(admin, `{"group":"nope"}`, 400)
	post(admin, `{"proxy":"https://x.com/;id"}`, 400)
	post(admin, `{"expires_in":-1}`, 400)
	post(admin, `{"expires_in":9223372036854775807}`, 400)
	post(admin, `not json`, 400)
	var count int64
	if tx.Model(&model.RegistrationToken{}).Count(&count); count != 0 {
		t.Fatalf("refused requests left %d tokens behind", count)
	}

	if resp := post(admin, ``, 201); resp.ExpiresAt != nil || resp.Token == "" {
		t.Errorf("empty body should use the server's defaults: %+v", resp)
	}
	for _, group := range []string{"AWS Tokyo", "e-group"} {
		resp := post(admin, `{"alias":"tokyo-01","group":"`+group+`","expires_in":3600}`, 201)
		rt, err := store.GetRegistrationToken(resp.Token)
		if err != nil {
			t.Fatal(err)
		}
		if rt.AliasPrefix == nil || *rt.AliasPrefix != "tokyo-01" || rt.NodeGroupID == nil || *rt.NodeGroupID != "e-group" {
			t.Errorf("token does not carry alias and group: %+v", rt)
		}
		if left := time.Until(rt.ExpiresAt); left > time.Hour || left < 59*time.Minute || resp.ExpiresAt == nil {
			t.Errorf("want an hour, token expires in %v (response %v)", left, resp.ExpiresAt)
		}
		if !strings.Contains(resp.InstallCmd, resp.Token) || !strings.Contains(resp.UserData, resp.Token) {
			t.Errorf("commands do not carry the token: %+v", resp)
		}
	}
}
