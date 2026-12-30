package handler

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/momaek/tolato/server/internal/auth"
	"github.com/momaek/tolato/server/internal/middleware"
	"github.com/momaek/tolato/server/internal/model"
	"github.com/momaek/tolato/server/internal/store"
)

// events returns the audit rows that name no node, oldest first.
func (s *totpServer) events() []model.AuditLog {
	s.t.Helper()
	var rows []model.AuditLog
	if err := store.DB.Where("node_id = ''").Order("id").Find(&rows).Error; err != nil {
		s.t.Fatal(err)
	}
	return rows
}

// wantEvents compares the rows added since the last call with want, each
// "event method result reason user_id username" with "-" for what is empty.
func (s *totpServer) wantEvents(seen *int, want ...string) {
	s.t.Helper()
	rows := s.events()[*seen:]
	*seen += len(rows)
	var got []string
	for _, r := range rows {
		f := []string{r.Metadata["event"], r.Metadata["method"], r.Metadata["result"], r.Metadata["reason"], r.UserID, r.Metadata["username"]}
		for i := range f {
			if f[i] == "" {
				f[i] = "-"
			}
		}
		got = append(got, strings.Join(f, " "))
		if !strings.HasPrefix(r.SourceIP, "198.1") {
			s.t.Errorf("%q came from %q", r.Command, r.SourceIP)
		}
	}
	if g, w := strings.Join(got, "\n"), strings.Join(want, "\n"); g != w {
		s.t.Errorf("audit rows:\n%s\nwant:\n%s", g, w)
	}
}

// noSecrets looks for secrets in everything the audit log and the server log say.
func (s *totpServer) noSecrets(secrets ...string) {
	s.t.Helper()
	var text strings.Builder
	for _, r := range s.events() {
		b, _ := json.Marshal(r.Metadata)
		fmt.Fprintf(&text, "%s\n%s\n", r.Command, b)
		if r.Stdout != nil || r.Stderr != nil {
			s.t.Errorf("%q has output", r.Command)
		}
	}
	for _, secret := range secrets {
		if secret == "" {
			s.t.Error("nothing to look for")
			continue
		}
		if strings.Contains(text.String(), secret) {
			s.t.Errorf("%q is in the audit log", secret)
		}
		if len(secret) > 6 && strings.Contains(s.logs.String(), secret) { // six digits can be part of a time
			s.t.Errorf("%q is in the server log", secret)
		}
	}
}

func TestAuditEvents_PasswordLogin(t *testing.T) {
	s := newTOTPServer(t)
	seen := 0
	login := func(username, password string) totpReply {
		return s.call("POST", "/api/auth/login", "", gin.H{"username": username, "password": password})
	}

	login("bob", "hunter2-wrong").want(t, 401, "unauthorized")
	login("nobody", "hunter2-wrong").want(t, 401, "unauthorized")
	login("a\nb\u202Ec", "hunter2-wrong").want(t, 401, "unauthorized")
	login("nul\x00", "hunter2-wrong").want(t, 401, "unauthorized")
	login(strings.Repeat("x", 50_000), "hunter2-wrong").want(t, 401, "unauthorized")
	s.wantEvents(&seen,
		"login password failure wrong_password u-bob bob",
		"login password failure unknown_user - nobody",
		"login password failure unknown_user - a b c",
		"login password failure error - nul ",
		"login password failure unknown_user - "+strings.Repeat("x", 127)+"…",
	)

	if err := store.UpdateUser("u-bob", map[string]any{"status": model.UserStatusDisabled}); err != nil {
		t.Fatal(err)
	}
	login("bob", totpPassword).want(t, 403, "forbidden")
	s.wantEvents(&seen, "login password failure account_disabled u-bob bob")
	if err := store.UpdateUser("u-bob", map[string]any{"status": model.UserStatusActive}); err != nil {
		t.Fatal(err)
	}

	// The first login, with one typo.
	first := s.login("bob")
	secret := first.Enrollment.Secret
	wrong := s.wrongCode(secret)
	s.enroll(first.ChallengeToken, wrong).want(t, 400, "invalid_code")
	enrolled := s.enroll(first.ChallengeToken, s.codeAt(secret, 0)).want(t, 200, "")
	recovery := enrolled.RecoveryCodes
	s.wantEvents(&seen,
		"login password first_factor - u-bob bob",
		"login totp_enroll failure invalid_code u-bob bob",
		"login totp_enroll success - u-bob bob",
	)

	s.advance(time.Minute)
	ch := s.login("bob").ChallengeToken
	code := s.codeAt(secret, 0)
	s.verify(ch, wrong).want(t, 400, "invalid_code")
	session := s.verify(ch, code).want(t, 200, "").Token
	s.verify(ch, code).want(t, 400, "challenge_invalid")
	ch = s.login("bob").ChallengeToken
	s.verify(ch, "AAAAA-AAAAA-AAAAA-AAAAA").want(t, 400, "invalid_code")
	s.verify(ch, recovery[0]).want(t, 200, "")
	s.wantEvents(&seen,
		"login password first_factor - u-bob bob",
		"login totp failure invalid_code u-bob bob",
		"login totp success - u-bob bob",
		"login totp failure challenge_invalid - -",
		"login password first_factor - u-bob bob",
		"login recovery failure invalid_code u-bob bob",
		"login recovery success - u-bob bob",
	)

	// An account disabled between the two steps.
	ch = s.login("bob").ChallengeToken
	if err := store.UpdateUser("u-bob", map[string]any{"status": model.UserStatusDisabled}); err != nil {
		t.Fatal(err)
	}
	s.verify(ch, recovery[1]).want(t, 400, "challenge_invalid")
	if err := store.UpdateUser("u-bob", map[string]any{"status": model.UserStatusActive}); err != nil {
		t.Fatal(err)
	}
	s.wantEvents(&seen, "login password first_factor - u-bob bob", "login recovery failure account_disabled u-bob bob")

	// Changing the second factor takes the same codes.
	reauth := func(path, password, code string) totpReply {
		return s.call("POST", "/api/auth/totp/"+path, session, gin.H{"password": password, "code": code})
	}
	reauth("rebind", "hunter2-wrong", recovery[1]).want(t, 403, "wrong_password")
	reauth("rebind", totpPassword, recovery[1]).want(t, 200, "")
	reauth("recovery-codes", totpPassword, "AAAAA-AAAAA-AAAAA-AAAAA").want(t, 400, "invalid_code")
	fresh := reauth("recovery-codes", totpPassword, recovery[2]).want(t, 200, "").RecoveryCodes
	s.wantEvents(&seen,
		"totp_rebind recovery failure wrong_password u-bob bob",
		"totp_rebind recovery success - u-bob bob",
		"recovery_codes recovery failure invalid_code u-bob bob",
		"recovery_codes recovery success - u-bob bob",
	)

	// Guessing, until the challenge dies and the account locks.
	s.advance(time.Minute)
	guess := s.login("bob").ChallengeToken
	for range 4 {
		s.verify(guess, s.wrongCode(secret)).want(t, 400, "invalid_code")
	}
	s.verify(guess, s.wrongCode(secret)).want(t, 400, "challenge_invalid")
	s.verify(s.login("bob").ChallengeToken, s.codeAt(secret, 0)).want(t, 429, "totp_locked")
	invalid := "login totp failure invalid_code u-bob bob"
	s.wantEvents(&seen, "login password first_factor - u-bob bob", invalid, invalid, invalid, invalid,
		"login totp failure too_many_codes u-bob bob",
		"login password first_factor - u-bob bob",
		"login totp failure locked u-bob bob")

	s.noSecrets(totpPassword, "hunter2-wrong", secret, first.Enrollment.OTPAuthURI, wrong, code, first.ChallengeToken, ch, guess,
		enrolled.Token, session, recovery[0], recovery[1], recovery[2], fresh[0], strings.ReplaceAll(recovery[0], "-", ""), "AAAAA")
}

func TestAuditEvents_SSOLogin(t *testing.T) {
	s := newSSOServer(t)
	seen := 0
	// attempt goes through single sign-on and returns where it ends.
	attempt := func(tamper func()) string {
		t.Helper()
		out := s.browse("GET", "/api/auth/oidc/login")
		to, err := url.Parse(out.Header.Get("Location"))
		if err != nil {
			t.Fatal(err)
		}
		s.nonce = to.Query().Get("nonce")
		if tamper != nil {
			tamper()
		}
		back := s.browse("GET", "/api/auth/oidc/callback?code=the-oidc-code&state="+url.QueryEscape(to.Query().Get("state")), out.Cookies()...)
		return back.Header.Get("Location")
	}
	wantEnd := func(got, code string) {
		t.Helper()
		if got != "/login?sso_error="+code {
			t.Errorf("ended at %q, want %s", got, code)
		}
	}

	wantEnd(s.browse("GET", "/api/auth/oidc/callback?error=access_denied&error_description=free-text").Header.Get("Location"), "sso_denied")
	wantEnd(s.browse("GET", "/api/auth/oidc/callback?code=the-oidc-code&state=forged-state").Header.Get("Location"), "sso_state")
	wantEnd(attempt(func() { s.nonce = "replayed" }), "sso_failed")
	s.redeem().want(t, 400, "challenge_invalid")
	s.wantEvents(&seen,
		"login oidc failure provider_denied - -",
		"login oidc failure state_mismatch - -",
		"login oidc failure exchange_failed - -",
		"login oidc failure challenge_invalid - -",
	)

	handoff := s.signOn()
	ch := s.redeem(handoff).want(t, 200, "")
	session := s.enroll(ch.ChallengeToken, s.codeAt(ch.Enrollment.Secret, 0)).want(t, 200, "").Token
	carol, err := store.GetUserByOIDCSubject("sub-carol")
	if err != nil {
		t.Fatal(err)
	}
	s.wantEvents(&seen, "login oidc first_factor - "+carol.ID+" carol", "login totp_enroll success - "+carol.ID+" carol")

	if err := store.UpdateUser(carol.ID, map[string]any{"status": model.UserStatusDisabled}); err != nil {
		t.Fatal(err)
	}
	wantEnd(attempt(nil), "sso_disabled")
	set := loadOIDCSettings(s.deps)
	set.AllowSignup = false
	raw, _ := json.Marshal(set)
	if err := store.SetSetting(auth.OIDCSettingKey, string(raw)); err != nil {
		t.Fatal(err)
	}
	s.claims = jwt.MapClaims{"sub": "sub-dave", "preferred_username": "dave\n" + strings.Repeat("x", 500)}
	wantEnd(attempt(nil), "sso_no_account")
	s.wantEvents(&seen, "login oidc failure account_disabled "+carol.ID+" carol",
		"login oidc failure no_account - dave "+strings.Repeat("x", 122)+"…")

	s.noSecrets("the-oidc-code", "forged-state", handoff.Value, ch.ChallengeToken, ch.Enrollment.Secret, session)
	if b, _ := json.Marshal(s.events()); strings.Contains(string(b), "free-text") {
		t.Error("the audit log quotes the callback's query")
	}
}

// Failed logins cost an attacker nothing, so what they can write is bounded by
// the rate limit of the route.
func TestAuditEvents_RefusedByTheLimiterAreNotWritten(t *testing.T) {
	s := newTOTPServer(t)
	for _, tc := range []struct {
		method, path string
		limit        int
	}{
		{"POST", "/api/auth/login", 20},
		{"POST", "/api/auth/totp/verify", 30},
		{"GET", "/api/auth/oidc/callback?error=x", 30},
	} {
		before, last := len(s.events()), 0
		for range tc.limit + 5 {
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(`{"username":"root","password":"wrong","challenge_token":"x","code":"000000"}`))
			w := httptest.NewRecorder()
			s.router.ServeHTTP(w, req)
			last = w.Code
		}
		if n := len(s.events()) - before; last != http.StatusTooManyRequests || n != tc.limit {
			t.Errorf("%s: last answer %d, %d rows, want %d", tc.path, last, n, tc.limit)
		}
	}
}

func TestAuditEvents_SourceIPCannotBeForged(t *testing.T) {
	s := newTOTPServer(t)
	for _, tc := range []struct {
		remote    string
		forwarded []string
		want      string
	}{
		{"203.0.113.7:1", []string{"198.51.100.1"}, "203.0.113.7"},
		{"203.0.113.8:1", []string{"127.0.0.1"}, "203.0.113.8"},
		{"[::ffff:203.0.113.9]:1", nil, "203.0.113.9"},
		{"127.0.0.1:1", []string{"198.51.100.1, 203.0.113.10"}, "203.0.113.10"},
		{"172.22.0.1:1", []string{"198.51.100.1", "203.0.113.11"}, "203.0.113.11"},
		{"127.0.0.1:1", []string{"'; DROP TABLE users; --"}, "127.0.0.1"},
	} {
		req := httptest.NewRequest("POST", "/api/auth/login", strings.NewReader(`{"username":"root","password":"wrong"}`))
		req.RemoteAddr = tc.remote
		for _, v := range tc.forwarded {
			req.Header.Add("X-Forwarded-For", v)
		}
		s.router.ServeHTTP(httptest.NewRecorder(), req)
		rows := s.events()
		if len(rows) == 0 || rows[len(rows)-1].SourceIP != tc.want {
			t.Errorf("%s with X-Forwarded-For %q: %+v, want %s", tc.remote, tc.forwarded, rows, tc.want)
		}
	}
}

func TestAuditEvents_NewCredentials(t *testing.T) {
	s := newTOTPServer(t)
	_, admin, _ := s.enrolled("root")
	_, bob, _ := s.enrolled("bob")
	seen := len(s.events())
	// next returns the one row added since the last call.
	next := func(event, source, userID string) model.AuditLog {
		t.Helper()
		rows := s.events()
		if len(rows) != seen+1 {
			t.Fatalf("%s: %d new audit rows, want 1", event, len(rows)-seen)
		}
		seen++
		r := rows[seen-1]
		if r.Metadata["event"] != event || r.Source != source || r.UserID != userID || "u-"+r.Actor != userID || !strings.HasPrefix(r.SourceIP, "198.18.") {
			t.Errorf("audit row: %+v", r)
		}
		return r
	}
	type issued struct {
		ID, Name, Key string
		KeyPrefix     string    `json:"key_prefix"`
		APIKey        string    `json:"api_key"`
		ExpiresAt     time.Time `json:"expires_at"`
	}
	parse := func(r totpReply) (k issued) {
		t.Helper()
		if err := json.Unmarshal([]byte(r.raw), &k); err != nil {
			t.Fatal(err)
		}
		return k
	}
	wantExpiry := func(r model.AuditLog, at time.Time) {
		t.Helper()
		if got, err := time.Parse(time.RFC3339, r.Metadata["expires_at"]); err != nil || !got.Equal(at.Truncate(time.Second)) {
			t.Errorf("audited expiry %q, want %s", r.Metadata["expires_at"], at)
		}
	}

	web := parse(s.call("POST", "/api/api-keys", bob, gin.H{"name": "ci\nkey", "permission": "readonly", "expires_in_days": 7}).want(t, 201, ""))
	r := next(model.EventAPIKeyCreated, "webui", "u-bob")
	if r.Metadata["key_id"] != web.ID || r.Metadata["key_prefix"] != web.KeyPrefix || r.Metadata["key_name"] != "ci key" || r.Metadata["permission"] != "readonly" {
		t.Errorf("web key: %+v", r.Metadata)
	}
	wantExpiry(r, web.ExpiresAt)

	verifier := "a-verifier-that-never-leaves-the-cli-process"
	sum := sha256.Sum256([]byte(verifier))
	code := s.call("POST", "/api/auth/cli/authorize", bob, gin.H{"redirect_uri": "http://127.0.0.1:5000/callback", "label": "laptop",
		"code_challenge": base64.RawURLEncoding.EncodeToString(sum[:]), "expires_in_days": 30}).want(t, 200, "").Code
	cli := parse(s.call("POST", "/api/auth/cli/exchange", "", gin.H{"code": code, "code_verifier": verifier}).want(t, 200, ""))
	r = next(model.EventAPIKeyCreated, "cli", "u-bob")
	if r.Metadata["key_name"] != "CLI on laptop" || !strings.HasPrefix(cli.APIKey, r.Metadata["key_prefix"]) {
		t.Errorf("CLI key: %+v", r.Metadata)
	}
	wantExpiry(r, cli.ExpiresAt)

	webToken := s.call("POST", "/api/nodes", admin, gin.H{"alias": "web"}).want(t, 201, "").Token
	r = next(model.EventRegistrationTokenCreated, "webui", "u-root")
	if r.Metadata["token_fingerprint"] != model.Fingerprint(webToken) || r.Metadata["alias"] != "web" || r.Metadata["expires_at"] != "never" {
		t.Errorf("web token: %+v", r.Metadata)
	}

	rootKey := parse(s.call("POST", "/api/api-keys", admin, gin.H{"name": "k", "permission": "writable", "expires_in_days": 1}).want(t, 201, ""))
	next(model.EventAPIKeyCreated, "webui", "u-root")
	enroll := s.call("POST", "/api/v1/nodes", rootKey.Key, gin.H{"expires_in": 3600}).want(t, 201, "")
	r = next(model.EventRegistrationTokenCreated, "api", "u-root")
	if r.Metadata["token_fingerprint"] != model.Fingerprint(enroll.Token) || r.APIKeyID == nil || *r.APIKeyID != rootKey.ID {
		t.Errorf("API token: %+v", r)
	}
	wantExpiry(r, parse(enroll).ExpiresAt)

	// Refusals issue nothing and record nothing.
	s.call("POST", "/api/api-keys", bob, gin.H{"name": "k", "permission": "readonly"}).want(t, 400, "invalid_expiry")
	s.call("POST", "/api/nodes", bob, nil).want(t, 403, "forbidden")
	s.call("POST", "/api/auth/cli/exchange", "", gin.H{"code": code, "code_verifier": verifier}).want(t, 400, "invalid_code")
	if n := len(s.events()); n != seen {
		t.Errorf("%d rows for refused requests", n-seen)
	}

	s.noSecrets(web.Key, cli.APIKey, rootKey.Key, webToken, enroll.Token, code, verifier, middleware.HashAPIKey(web.Key))
}

// Logins and new credentials are for admins. No filter, id or odd path may get a
// member to somebody else's, however many nodes they have been granted.
func TestAuditEvents_AreHiddenFromMembers(t *testing.T) {
	s := newTOTPServer(t)
	_, admin, _ := s.enrolled("root")
	_, bob, _ := s.enrolled("bob")
	s.call("POST", "/api/api-keys", admin, gin.H{"name": "secret-project", "permission": "readonly", "expires_in_days": 7}).want(t, 201, "")
	s.call("POST", "/api/nodes", admin, nil).want(t, 201, "")
	bobKey := struct{ Key string }{}
	_ = json.Unmarshal([]byte(s.call("POST", "/api/api-keys", bob, gin.H{"name": "k", "permission": "readonly", "expires_in_days": 7}).want(t, 201, "").raw), &bobKey)

	if err := store.DB.Create(&model.Node{ID: "n", Name: "n", AgentSecret: "s"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := store.CreateAuditLog(&model.AuditLog{NodeID: "n", Command: "uptime", SourceIP: "203.0.113.7"}); err != nil {
		t.Fatal(err)
	}
	list := func(token, query string) []model.AuditLogItem {
		t.Helper()
		var page struct {
			Items []model.AuditLogItem
			Total int
		}
		r := s.call("GET", "/api/audit-logs?page_size=100&"+query, token, nil).want(t, 200, "")
		if err := json.Unmarshal([]byte(r.raw), &page); err != nil || page.Total != len(page.Items) {
			t.Fatalf("%s: %v, total %d with %d rows", query, err, page.Total, len(page.Items))
		}
		return page.Items
	}
	events := s.events()
	if len(events) < 7 {
		t.Fatalf("only %d events to look for", len(events))
	}
	filters := []string{"metadata.event=login", "metadata.event=api_key_created", "metadata.username=root", "metadata.key_name=secret-project",
		"keyword=login", "keyword=created", "node_id=&keyword=login", "node_id=n&keyword=login", "page=1&node_id=&metadata.event=login"}

	grant := func(objectType, objectID string) {
		t.Helper()
		store.DB.Where("1 = 1").Delete(&model.Grant{})
		if objectType == "" {
			return
		}
		if err := store.DB.Create(&model.Grant{ID: "g", SubjectType: model.SubjectUser, SubjectID: "u-bob",
			ObjectType: objectType, ObjectID: objectID, Level: model.LevelManager}).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, g := range []struct {
		objectType, objectID string
		rows                 int
	}{{"", "", 0}, {model.ObjectNode, "n", 1}, {model.ObjectNode, "", 0}, {model.ObjectAll, "", 1}} {
		grant(g.objectType, g.objectID)
		if rows := list(bob, ""); len(rows) != g.rows || g.rows == 1 && (rows[0].Command != "uptime" || rows[0].SourceIP != "203.0.113.7") {
			t.Errorf("grant %+v: member sees %+v", g, rows)
		}
		for _, e := range events {
			if rows := list(bob, fmt.Sprintf("id=%d", e.ID)); len(rows) != 0 {
				t.Errorf("grant %+v: member got %q by id", g, rows[0].Command)
			}
		}
		for _, f := range filters {
			// Naming a node outside the grant is a 404, which is as good.
			if r := s.call("GET", "/api/audit-logs?"+f, bob, nil); r.code == 200 && !strings.Contains(r.raw, `"total":0`) || r.code != 200 && r.code != 404 {
				t.Errorf("grant %+v, %s: %d %s", g, f, r.code, r.raw)
			}
		}
		for path, token := range map[string]string{"/api/nodes//commands": bob, "/api/v1/nodes//commands": bobKey.Key} {
			if r := s.call("GET", path, token, nil); strings.Contains(r.raw, "[login") || strings.Contains(r.raw, "created]") {
				t.Errorf("grant %+v, %s: %s", g, path, r.raw)
			}
		}
	}

	if rows := list(admin, ""); len(rows) != len(events)+1 {
		t.Errorf("admin sees %d rows, want %d", len(rows), len(events)+1)
	}
	for _, e := range events {
		if rows := list(admin, fmt.Sprintf("id=%d", e.ID)); len(rows) != 1 || rows[0].SourceIP != e.SourceIP || rows[0].SourceIP == "" {
			t.Errorf("admin asking for row %d: %+v", e.ID, rows)
		}
	}
}

// Every audit row written while serving a request says where it came from.
func TestAuditRowsNameTheirSource(t *testing.T) {
	found := 0
	for _, dir := range []string{".", "../agent"} {
		files, err := filepath.Glob(dir + "/*.go")
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range files {
			if strings.HasSuffix(name, "_test.go") {
				continue
			}
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, name, nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			ast.Inspect(f, func(n ast.Node) bool {
				lit, ok := n.(*ast.CompositeLit)
				if !ok {
					return true
				}
				if sel, ok := lit.Type.(*ast.SelectorExpr); !ok || sel.Sel.Name != "AuditLog" {
					return true
				}
				found++
				for _, e := range lit.Elts {
					if kv, ok := e.(*ast.KeyValueExpr); ok {
						if id, ok := kv.Key.(*ast.Ident); ok && id.Name == "SourceIP" {
							return true
						}
					}
				}
				t.Errorf("%s: audit row without SourceIP", fset.Position(lit.Pos()))
				return true
			})
		}
	}
	if found < 10 {
		t.Errorf("found only %d audit rows; this test no longer matches how they are written", found)
	}
}
