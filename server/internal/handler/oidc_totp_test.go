package handler

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/momaek/tolato/server/internal/auth"
	"github.com/momaek/tolato/server/internal/middleware"
	"github.com/momaek/tolato/server/internal/model"
	"github.com/momaek/tolato/server/internal/settings"
	"github.com/momaek/tolato/server/internal/store"
)

// ssoServer is a totpServer with single sign-on against a fake identity
// provider, which vouches for whoever the test says.
type ssoServer struct {
	*totpServer
	claims jwt.MapClaims // identity the provider returns next
	nonce  string
}

func newSSOServer(t *testing.T) *ssoServer {
	s := &ssoServer{totpServer: newTOTPServer(t)}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	idp := httptest.NewServer(mux)
	t.Cleanup(idp.Close)
	reply := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, gin.H{"issuer": idp.URL, "authorization_endpoint": idp.URL + "/auth", "token_endpoint": idp.URL + "/token",
			"jwks_uri": idp.URL + "/keys", "id_token_signing_alg_values_supported": []string{"RS256"}})
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, gin.H{"keys": []gin.H{{"kty": "RSA", "alg": "RS256", "use": "sig", "kid": "k",
			"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()), "e": "AQAB"}}})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, _ *http.Request) {
		claims := jwt.MapClaims{"iss": idp.URL, "aud": "tolato", "nonce": s.nonce,
			"iat": time.Now().Unix(), "exp": time.Now().Add(time.Minute).Unix()}
		for k, v := range s.claims {
			claims[k] = v
		}
		tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
		tok.Header["kid"] = "k"
		signed, err := tok.SignedString(key)
		if err != nil {
			t.Error(err)
		}
		reply(w, gin.H{"access_token": "a", "token_type": "Bearer", "id_token": signed})
	})

	oldHook := store.OnSettingChanged
	t.Cleanup(func() { store.OnSettingChanged = oldHook })
	s.deps.OIDC, s.deps.Settings = auth.NewOIDCManager(), settings.New()
	raw, _ := json.Marshal(model.OIDCSettings{Enabled: true, Issuer: idp.URL, ClientID: "tolato", ClientSecret: "s", AllowSignup: true})
	if err := store.SetSetting(auth.OIDCSettingKey, string(raw)); err != nil {
		t.Fatal(err)
	}
	s.claims = jwt.MapClaims{"sub": "sub-carol", "preferred_username": "carol"}
	return s
}

// browse sends a request the way a browser does, with cookies and no token.
func (s *ssoServer) browse(method, path string, cookies ...*http.Cookie) *http.Response {
	req := httptest.NewRequest(method, path, nil)
	n := s.callers.Add(1)
	req.RemoteAddr = fmt.Sprintf("198.19.%d.%d:1", n/250, n%250+1)
	for _, c := range cookies {
		req.AddCookie(c)
	}
	w := httptest.NewRecorder()
	s.router.ServeHTTP(w, req)
	return w.Result()
}

// signOn goes to the identity provider and back, and returns the cookie that
// the callback leaves for the login page.
func (s *ssoServer) signOn() *http.Cookie {
	s.t.Helper()
	out := s.browse("GET", "/api/auth/oidc/login")
	to, err := url.Parse(out.Header.Get("Location"))
	if err != nil || out.StatusCode != http.StatusFound || to.Query().Get("state") == "" {
		s.t.Fatalf("login: %d %q %v", out.StatusCode, out.Header.Get("Location"), err)
	}
	s.nonce = to.Query().Get("nonce")
	back := s.browse("GET", "/api/auth/oidc/callback?code=c&state="+url.QueryEscape(to.Query().Get("state")), out.Cookies()...)
	if loc := back.Header.Get("Location"); back.StatusCode != http.StatusFound || loc != "/login?sso=1" {
		s.t.Fatalf("callback: %d %q", back.StatusCode, loc)
	}
	var handoff *http.Cookie
	cleared := map[string]bool{}
	for _, c := range back.Cookies() {
		if c.MaxAge < 0 {
			cleared[c.Name] = true
		} else {
			handoff = c
		}
	}
	if handoff == nil || handoff.Name != oidcHandoffCookie || !handoff.HttpOnly || handoff.SameSite != http.SameSiteLaxMode {
		s.t.Fatalf("handoff cookie: %+v", handoff)
	}
	if !cleared[oidcStateCookie] || !cleared[oidcNonceCookie] {
		s.t.Errorf("state and nonce outlive the attempt: %v", cleared)
	}
	body, _ := io.ReadAll(back.Body)
	if strings.Contains(string(body), handoff.Value) {
		s.t.Error("the callback page shows the handoff token")
	}
	return handoff
}

func (s *ssoServer) redeem(cookies ...*http.Cookie) totpReply {
	res := s.browse("POST", "/api/auth/oidc/challenge", cookies...)
	body, _ := io.ReadAll(res.Body)
	r := totpReply{code: res.StatusCode, raw: string(body)}
	_ = json.Unmarshal(body, &r)
	return r
}

// sso signs on and returns the start of the second step.
func (s *ssoServer) sso() totpReply {
	s.t.Helper()
	r := s.redeem(s.signOn()).want(s.t, 200, "")
	if r.Token != "" || r.ChallengeToken == "" || strings.Contains(r.raw, `"token"`) {
		s.t.Fatalf("single sign-on alone must yield a challenge and no session: %s", r.raw)
	}
	return r
}

// ssoEnrolled takes the current identity through its first login.
func (s *ssoServer) ssoEnrolled() (secret, token string, recovery []string) {
	s.t.Helper()
	ch := s.sso()
	if ch.Status != model.LoginTOTPEnrollmentRequired || ch.Enrollment == nil {
		s.t.Fatalf("want an enrollment challenge: %s", ch.raw)
	}
	r := s.enroll(ch.ChallengeToken, s.codeAt(ch.Enrollment.Secret, 0)).want(s.t, 200, "")
	if r.Token == "" || len(r.RecoveryCodes) != 10 {
		s.t.Fatalf("want a session and recovery codes: %s", r.raw)
	}
	return ch.Enrollment.Secret, r.Token, r.RecoveryCodes
}

func (s *ssoServer) wantSSOSession(token string) {
	s.t.Helper()
	claims, err := middleware.ParseTokenString(token)
	if err != nil || claims.AuthMethod != middleware.AuthMethodOIDCTOTP {
		s.t.Errorf("session claims: %+v %v", claims, err)
	}
	s.call("GET", "/api/auth/me", token, nil).want(s.t, 200, "")
}

func TestSSO_AloneIsNotASession(t *testing.T) {
	s := newSSOServer(t)
	srv := httptest.NewServer(s.router)
	defer srv.Close()

	refused := func(token string) {
		t.Helper()
		for _, r := range []struct{ method, path string }{
			{"GET", "/api/auth/me"}, {"GET", "/api/nodes"}, {"POST", "/api/api-keys"}, {"POST", "/api/auth/cli/authorize"},
			{"POST", "/api/auth/totp/rebind"}, {"GET", "/api/v1/nodes"},
		} {
			s.call(r.method, r.path, token, gin.H{}).want(t, 401, "unauthorized")
		}
		for _, path := range []string{"/ws/chat", "/ws/terminal"} {
			if _, typ := s.dial(srv, path, token); typ == "auth_ok" {
				t.Errorf("%s accepted it", path)
			}
		}
	}

	s.redeem().want(t, 400, "challenge_invalid")
	s.redeem(&http.Cookie{Name: oidcHandoffCookie, Value: "made-up"}).want(t, 400, "challenge_invalid")

	// The handoff is good for nothing but the exchange, once, and not for long.
	handoff := s.signOn()
	refused(handoff.Value)
	s.verify(handoff.Value, "000000").want(t, 400, "challenge_invalid")
	s.enroll(handoff.Value, "000000").want(t, 400, "challenge_invalid")
	ch := s.redeem(handoff).want(t, 200, "")
	s.redeem(handoff).want(t, 400, "challenge_invalid")
	refused(ch.ChallengeToken)
	// Nor can a challenge that is further along be turned back into one.
	s.redeem(&http.Cookie{Name: oidcHandoffCookie, Value: ch.ChallengeToken}).want(t, 400, "challenge_invalid")

	late := s.signOn()
	s.advance(3 * time.Minute)
	s.redeem(late).want(t, 400, "challenge_invalid")

	u, err := store.GetUserByOIDCSubject("sub-carol")
	if err != nil || u.LastLoginAt != nil {
		t.Errorf("an unfinished login counts as one: %+v %v", u, err)
	}

	secret, token, _ := s.ssoEnrolled()
	s.wantSSOSession(token)
	if _, typ := s.dial(srv, "/ws/chat", token); typ != "auth_ok" {
		t.Errorf("a real session was refused: %s", typ)
	}

	for _, leaked := range []string{handoff.Value, late.Value, ch.ChallengeToken, secret, token} {
		if strings.Contains(s.logs.String(), leaked) {
			t.Errorf("%q is in the log", leaked)
		}
	}

	// A session from when single sign-on was enough, for either kind of user.
	for _, id := range []string{u.ID, "u-bob"} {
		now, err := store.GetUserByID(id)
		if err != nil {
			t.Fatal(err)
		}
		old, _, err := middleware.GenerateToken(now, "oidc")
		if err != nil {
			t.Fatal(err)
		}
		refused(old)
	}
}

func TestSSO_SecondStep(t *testing.T) {
	s := newSSOServer(t)
	secret, _, recovery := s.ssoEnrolled()

	s.advance(time.Minute)
	ch := s.sso()
	if ch.Status != model.LoginTOTPRequired || ch.Enrollment != nil {
		t.Fatalf("an enrolled user must be asked for a code: %s", ch.raw)
	}
	s.enroll(ch.ChallengeToken, s.codeAt(secret, 0)).want(t, 400, "challenge_invalid")
	code := s.codeAt(secret, 0)
	s.wantSSOSession(s.verify(ch.ChallengeToken, code).want(t, 200, "").Token)
	s.verify(ch.ChallengeToken, s.codeAt(secret, 1)).want(t, 400, "challenge_invalid")
	s.verify(s.sso().ChallengeToken, code).want(t, 400, "invalid_code") // used

	s.verify(s.sso().ChallengeToken, recovery[0]).want(t, 200, "")
	s.verify(s.sso().ChallengeToken, recovery[0]).want(t, 400, "invalid_code")

	// Signing on again doesn't give new guesses.
	s.advance(time.Minute)
	s.verify(s.sso().ChallengeToken, s.codeAt(secret, 0)).want(t, 200, "") // clears the count
	s.advance(time.Minute)
	for range 5 {
		s.verify(s.sso().ChallengeToken, s.wrongCode(secret)).want(t, 400, "invalid_code")
	}
	s.verify(s.sso().ChallengeToken, s.codeAt(secret, 0)).want(t, 429, "totp_locked")
}

func TestSSO_LinkingKeepsTheSecondFactor(t *testing.T) {
	s := newSSOServer(t)
	secret, _, recovery := s.enrolled("bob")
	if err := store.UpdateUser("u-bob", map[string]any{"email": "bob@example.com"}); err != nil {
		t.Fatal(err)
	}
	s.advance(time.Minute)
	pending := s.login("bob")

	s.claims = jwt.MapClaims{"sub": "sub-bob", "email": "bob@example.com", "email_verified": true}
	ch := s.sso()
	if ch.Status != model.LoginTOTPRequired || ch.Enrollment != nil {
		t.Fatalf("linking an account got around its authenticator: %s", ch.raw)
	}
	u, err := store.GetUserByID("u-bob")
	if err != nil || u.AuthSource != model.AuthSourceOIDC || u.PasswordHash != "" {
		t.Fatalf("linked user: %+v %v", u, err)
	}
	if n, _ := store.CountRecoveryCodes("u-bob"); n != 10 {
		t.Errorf("%d recovery codes left, want 10", n)
	}

	// The password is out, along with a login begun with it.
	s.verify(pending.ChallengeToken, s.codeAt(secret, 0)).want(t, 400, "challenge_invalid")
	s.call("POST", "/api/auth/login", "", gin.H{"username": "bob", "password": totpPassword}).want(t, 401, "unauthorized")

	s.verify(ch.ChallengeToken, s.wrongCode(secret)).want(t, 400, "invalid_code")
	s.wantSSOSession(s.verify(ch.ChallengeToken, s.codeAt(secret, 0)).want(t, 200, "").Token)
	s.verify(s.sso().ChallengeToken, recovery[0]).want(t, 200, "")
}

func TestSSO_SelfService(t *testing.T) {
	s := newSSOServer(t)
	old, token, recovery := s.ssoEnrolled()
	reauth := func(path string, body gin.H) totpReply {
		return s.call("POST", "/api/auth/totp/"+path, token, body)
	}

	// There is no password to ask for, so only the authenticator itself will do.
	for _, path := range []string{"rebind", "recovery-codes"} {
		reauth(path, gin.H{}).want(t, 400, "bad_request")
		reauth(path, gin.H{"code": recovery[0]}).want(t, 400, "invalid_code")
		reauth(path, gin.H{"code": recovery[0], "password": "anything"}).want(t, 400, "invalid_code")
		reauth(path, gin.H{"code": s.codeAt(old, -1)}).want(t, 400, "invalid_code") // no newer than the one used to enroll
	}
	if r := s.call("GET", "/api/auth/totp", token, nil).want(t, 200, ""); !r.Enabled || r.Remaining != 10 {
		t.Errorf("status: %s", r.raw)
	}

	s.advance(time.Minute)
	code := s.codeAt(old, 0)
	codes := reauth("recovery-codes", gin.H{"code": code}).want(t, 200, "").RecoveryCodes
	if len(codes) != 10 || codes[0] == recovery[0] {
		t.Fatalf("new codes: %v", codes)
	}
	reauth("rebind", gin.H{"code": code}).want(t, 400, "invalid_code") // one code, one use
	s.verify(s.sso().ChallengeToken, recovery[0]).want(t, 400, "invalid_code")

	s.advance(time.Minute)
	ch := reauth("rebind", gin.H{"code": s.codeAt(old, 0)}).want(t, 200, "")
	if ch.Enrollment == nil || ch.Enrollment.Secret == old {
		t.Fatalf("want a new secret: %s", ch.raw)
	}
	done := s.enroll(ch.ChallengeToken, s.codeAt(ch.Enrollment.Secret, 0)).want(t, 200, "")
	s.call("GET", "/api/auth/me", token, nil).want(t, 401, "unauthorized")
	s.wantSSOSession(done.Token)

	// Guessing with a stolen session runs into the same lock as at login.
	token = done.Token
	s.advance(time.Minute)
	for range 5 {
		reauth("rebind", gin.H{"code": s.wrongCode(ch.Enrollment.Secret)}).want(t, 400, "invalid_code")
	}
	reauth("recovery-codes", gin.H{"code": s.codeAt(ch.Enrollment.Secret, 0)}).want(t, 429, "totp_locked")

	// Leaving the password out is no way around it for those who have one.
	secret, bob, _ := s.enrolled("bob")
	s.advance(time.Minute)
	s.call("POST", "/api/auth/totp/rebind", bob, gin.H{"code": s.codeAt(secret, 0)}).want(t, 403, "wrong_password")
}

func TestSSO_AdminReset(t *testing.T) {
	s := newSSOServer(t)
	srv := httptest.NewServer(s.router)
	defer srv.Close()
	_, admin, _ := s.enrolled("root")
	secret, carol, _ := s.ssoEnrolled()
	u, err := store.GetUserByOIDCSubject("sub-carol")
	if err != nil {
		t.Fatal(err)
	}
	conn, typ := s.dial(srv, "/ws/chat", carol)
	if typ != "auth_ok" {
		t.Fatal(typ)
	}
	pending := s.signOn()

	s.call("POST", "/api/users/"+u.ID+"/reset-totp", carol, nil).want(t, 403, "forbidden")
	s.call("POST", "/api/users/"+u.ID+"/reset-totp", admin, nil).want(t, 200, "")

	s.call("GET", "/api/auth/me", carol, nil).want(t, 401, "unauthorized")
	if !closed(conn) {
		t.Error("a socket survived the reset")
	}
	s.redeem(pending).want(t, 400, "challenge_invalid")
	if fresh, _, _ := s.ssoEnrolled(); fresh == secret {
		t.Error("the old secret came back")
	}
}
