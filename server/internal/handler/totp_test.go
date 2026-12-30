package handler

import (
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/gorilla/websocket"
	"github.com/momaek/tolato/server/internal/auth"
	"github.com/momaek/tolato/server/internal/config"
	"github.com/momaek/tolato/server/internal/middleware"
	"github.com/momaek/tolato/server/internal/model"
	"github.com/momaek/tolato/server/internal/node"
	"github.com/momaek/tolato/server/internal/store"
	"golang.org/x/crypto/bcrypt"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

const (
	totpPassword = "correct horse"
	totpKey      = "test-encrypt-key"
)

// totpServer is a whole server on its own schema with two local users, "root"
// (admin) and "bob" (member), whose clock the test controls.
type totpServer struct {
	t       *testing.T
	dsn     string
	deps    *Deps
	router  *gin.Engine
	logs    *lockedBuffer
	skew    atomic.Int64 // seconds
	callers atomic.Int64
}

func newTOTPServer(t *testing.T) *totpServer {
	t.Helper()
	dsn := os.Getenv("TOLATO_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set TOLATO_TEST_POSTGRES_DSN to a disposable PostgreSQL database")
	}
	admin, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	ns := fmt.Sprintf("tolato_totp_%d", time.Now().UnixNano())
	if err := admin.Exec("CREATE SCHEMA " + ns).Error; err != nil {
		t.Fatal(err)
	}
	oldDB, oldWriter, oldJWT := store.DB, gin.DefaultWriter, middleware.JWTSecret
	s := &totpServer{t: t, dsn: dsn + " search_path=" + ns, logs: &lockedBuffer{}}
	if err := store.InitDB(s.dsn); err != nil {
		t.Fatal(err)
	}
	gin.DefaultWriter, middleware.JWTSecret = s.logs, "test-jwt"
	log.SetOutput(s.logs)
	t.Cleanup(func() {
		log.SetOutput(os.Stderr)
		gin.DefaultWriter, middleware.JWTSecret = oldWriter, oldJWT
		if sqlDB, err := store.DB.DB(); err == nil {
			sqlDB.Close()
		}
		store.DB = oldDB
		admin.Exec("DROP SCHEMA " + ns + " CASCADE")
		if sqlDB, err := admin.DB(); err == nil {
			sqlDB.Close()
		}
	})

	// The cheapest hash: these tests sign in dozens of times.
	hash, err := bcrypt.GenerateFromPassword([]byte(totpPassword), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	for id, role := range map[string]string{"root": model.RoleAdmin, "bob": model.RoleMember} {
		if err := store.CreateUser(&model.User{ID: "u-" + id, Username: id, PasswordHash: string(hash), Role: role,
			Status: model.UserStatusActive, AuthSource: model.AuthSourceLocal}); err != nil {
			t.Fatal(err)
		}
	}
	s.useKey(totpKey)
	return s
}

// useKey restarts the server's handlers with the given encrypt_key(s).
func (s *totpServer) useKey(key string, previous ...string) {
	s.t.Helper()
	box, err := auth.NewSecretBox(key, previous...)
	if err != nil {
		s.t.Fatal(err)
	}
	sf := auth.NewSecondFactor(box, "")
	sf.Now = s.now
	s.deps = &Deps{Config: &config.Config{}, NodeManager: node.NewNodeManager(), TOTP: sf}
	s.router = SetupRouter(s.deps)
}

func (s *totpServer) now() time.Time {
	return time.Now().Add(time.Duration(s.skew.Load()) * time.Second)
}

func (s *totpServer) advance(d time.Duration) { s.skew.Add(int64(d / time.Second)) }

type totpReply struct {
	code int
	raw  string
	Error,
	Message string
	Status         string                `json:"status"`
	ChallengeToken string                `json:"challenge_token"`
	Enrollment     *model.TOTPEnrollment `json:"enrollment"`
	Token          string                `json:"token"`
	RecoveryCodes  []string              `json:"recovery_codes"`
	RetryAfter     int                   `json:"retry_after"`
	Enabled        bool                  `json:"enabled"`
	Remaining      int                   `json:"recovery_codes_remaining"`
	Code           string                `json:"code"`
}

// call sends one request, each from its own address so that the per-address
// limiter stays out of the way.
func (s *totpServer) call(method, path, bearer string, body any) totpReply {
	b, _ := json.Marshal(body)
	req := httptest.NewRequest(method, path, strings.NewReader(string(b)))
	n := s.callers.Add(1)
	req.RemoteAddr = fmt.Sprintf("198.18.%d.%d:1", n/250, n%250+1)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	w := httptest.NewRecorder()
	s.router.ServeHTTP(w, req)
	r := totpReply{code: w.Code, raw: w.Body.String()}
	_ = json.Unmarshal(w.Body.Bytes(), &r)
	return r
}

func (r totpReply) want(t *testing.T, code int, errCode string) totpReply {
	t.Helper()
	if r.code != code || r.Error != errCode {
		t.Fatalf("got %d %q, want %d %q: %s", r.code, r.Error, code, errCode, r.raw)
	}
	return r
}

func (s *totpServer) login(username string) totpReply {
	s.t.Helper()
	r := s.call("POST", "/api/auth/login", "", gin.H{"username": username, "password": totpPassword}).want(s.t, 200, "")
	if r.Token != "" || r.ChallengeToken == "" || strings.Contains(r.raw, `"token"`) {
		s.t.Fatalf("a password alone must yield a challenge and no session: %s", r.raw)
	}
	return r
}

func (s *totpServer) verify(challenge, code string) totpReply {
	return s.call("POST", "/api/auth/totp/verify", "", gin.H{"challenge_token": challenge, "code": code})
}

func (s *totpServer) enroll(challenge, code string) totpReply {
	return s.call("POST", "/api/auth/totp/enroll", "", gin.H{"challenge_token": challenge, "code": code})
}

// codeAt is an authenticator app written independently of the server's code.
func (s *totpServer) codeAt(secret string, offset int64) string {
	s.t.Helper()
	key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(secret)
	if err != nil {
		s.t.Fatal(err)
	}
	msg := binary.BigEndian.AppendUint64(nil, uint64(s.now().Unix()/30+offset))
	mac := hmac.New(sha1.New, key)
	mac.Write(msg)
	sum := mac.Sum(nil)
	return fmt.Sprintf("%06d", binary.BigEndian.Uint32(sum[sum[19]&15:])&0x7fffffff%1000000)
}

// wrongCode is six digits that no step near now accepts.
func (s *totpServer) wrongCode(secret string) string {
	valid := map[string]bool{}
	for off := int64(-3); off <= 3; off++ {
		valid[s.codeAt(secret, off)] = true
	}
	for i := 0; ; i++ {
		if c := fmt.Sprintf("%06d", i); !valid[c] {
			return c
		}
	}
}

// enrolled takes a user through their first login.
func (s *totpServer) enrolled(username string) (secret, token string, recovery []string) {
	s.t.Helper()
	ch := s.login(username)
	if ch.Status != model.LoginTOTPEnrollmentRequired || ch.Enrollment == nil {
		s.t.Fatalf("want an enrollment challenge: %s", ch.raw)
	}
	r := s.enroll(ch.ChallengeToken, s.codeAt(ch.Enrollment.Secret, 0)).want(s.t, 200, "")
	if r.Token == "" || len(r.RecoveryCodes) != 10 {
		s.t.Fatalf("want a session and recovery codes: %s", r.raw)
	}
	return ch.Enrollment.Secret, r.Token, r.RecoveryCodes
}

// dial opens a chat or terminal socket and authenticates with token.
func (s *totpServer) dial(srv *httptest.Server, path, token string) (*websocket.Conn, string) {
	s.t.Helper()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http")+path, nil)
	if err != nil {
		s.t.Fatal(err)
	}
	s.t.Cleanup(func() { conn.Close() })
	if err := conn.WriteJSON(gin.H{"type": "auth", "payload": gin.H{"token": token}}); err != nil {
		s.t.Fatal(err)
	}
	var msg struct{ Type string }
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if err := conn.ReadJSON(&msg); err != nil {
		s.t.Fatal(err)
	}
	return conn, msg.Type
}

func TestTOTP_PasswordAloneIsNotASession(t *testing.T) {
	s := newTOTPServer(t)
	srv := httptest.NewServer(s.router)
	defer srv.Close()

	check := func(challenge string) {
		t.Helper()
		for _, r := range []struct{ method, path string }{
			{"GET", "/api/auth/me"}, {"GET", "/api/nodes"}, {"GET", "/api/users"}, {"GET", "/api/auth/totp"},
			{"PUT", "/api/auth/password"}, {"POST", "/api/api-keys"}, {"POST", "/api/auth/cli/authorize"},
			{"POST", "/api/auth/totp/rebind"}, {"POST", "/api/auth/totp/recovery-codes"},
			{"GET", "/api/v1/nodes"}, {"GET", "/api/v1/metrics"}, {"DELETE", "/api/v1/auth/key"},
		} {
			s.call(r.method, r.path, challenge, gin.H{}).want(t, 401, "unauthorized")
		}
		for _, path := range []string{"/ws/chat", "/ws/terminal"} {
			if _, typ := s.dial(srv, path, challenge); typ == "auth_ok" {
				t.Errorf("%s accepted a challenge token", path)
			}
		}
		s.call("POST", "/api/auth/cli/exchange", "", gin.H{"code": challenge, "code_verifier": "x"}).want(t, 400, "invalid_code")
	}

	ch := s.login("root")
	check(ch.ChallengeToken)
	// There is no skipping: the verify step does nothing for an unenrolled user.
	s.verify(ch.ChallengeToken, s.codeAt(ch.Enrollment.Secret, 0)).want(t, 400, "challenge_invalid")

	secret, token, _ := s.enrolled("root")
	s.call("GET", "/api/auth/me", token, nil).want(t, 200, "")
	if _, typ := s.dial(srv, "/ws/chat", token); typ != "auth_ok" {
		t.Errorf("a real session was refused: %s", typ)
	}

	again := s.login("root")
	if again.Status != model.LoginTOTPRequired || again.Enrollment != nil {
		t.Fatalf("an enrolled user must be asked for a code: %s", again.raw)
	}
	check(again.ChallengeToken)
	// Nor can a verify challenge be used to enroll something else.
	s.enroll(again.ChallengeToken, s.codeAt(secret, 1)).want(t, 400, "challenge_invalid")

	s.call("POST", "/api/auth/login", "", gin.H{"username": "root", "password": "wrong"}).want(t, 401, "unauthorized")
}

func TestTOTP_Enrollment(t *testing.T) {
	s := newTOTPServer(t)
	first, second := s.login("root"), s.login("root")
	if first.Enrollment.Secret == second.Enrollment.Secret {
		t.Fatal("two logins were given the same secret")
	}
	if key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(first.Enrollment.Secret); err != nil || len(key) < 20 {
		t.Fatalf("secret is %d bytes (%v), want at least 160 bits", len(key), err)
	}

	s.enroll(first.ChallengeToken, s.wrongCode(first.Enrollment.Secret)).want(t, 400, "invalid_code")
	if on, err := store.TOTPUserIDs(); err != nil || len(on) != 0 {
		t.Fatalf("a secret took effect without a valid code: %v %v", on, err)
	}
	code := s.codeAt(first.Enrollment.Secret, 0)
	ok := s.enroll(first.ChallengeToken, code).want(t, 200, "")

	s.enroll(first.ChallengeToken, s.codeAt(first.Enrollment.Secret, 1)).want(t, 400, "challenge_invalid")
	s.enroll(second.ChallengeToken, s.codeAt(second.Enrollment.Secret, 0)).want(t, 400, "challenge_invalid")

	// The code that proved the enrollment is spent too.
	s.verify(s.login("root").ChallengeToken, code).want(t, 400, "invalid_code")

	// What is stored is neither the secret nor the codes.
	key, _ := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(first.Enrollment.Secret)
	var row model.UserTOTP
	if err := store.DB.Take(&row, "user_id = ?", "u-root").Error; err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(row.SecretEnc, "v1:") || strings.Contains(row.SecretEnc, first.Enrollment.Secret) ||
		strings.Contains(row.SecretEnc, base64.RawStdEncoding.EncodeToString(key)) {
		t.Errorf("secret is stored in the clear: %s", row.SecretEnc)
	}
	var stored []model.TOTPRecoveryCode
	store.DB.Find(&stored)
	for _, rc := range stored {
		if len(rc.CodeHash) != 64 {
			t.Errorf("recovery code is not stored as a hash: %q", rc.CodeHash)
		}
	}

	// And neither shows up anywhere it shouldn't.
	seen := s.logs.String() + s.call("GET", "/api/auth/me", ok.Token, nil).raw + s.call("GET", "/api/users", ok.Token, nil).raw +
		s.call("GET", "/api/auth/totp", ok.Token, nil).raw
	for _, secret := range append(ok.RecoveryCodes, first.Enrollment.Secret, row.SecretEnc, first.ChallengeToken, ok.Token) {
		if strings.Contains(seen, secret) {
			t.Errorf("%q leaked into a log or response", secret)
		}
	}
}

func TestTOTP_CodesWorkOnce(t *testing.T) {
	s := newTOTPServer(t)
	secret, _, recovery := s.enrolled("bob")

	s.advance(time.Minute)
	code := s.codeAt(secret, 0)
	ch := s.login("bob").ChallengeToken
	r := s.verify(ch, code).want(t, 200, "")
	if r.Token == "" || len(r.RecoveryCodes) != 0 {
		t.Errorf("unexpected answer: %s", r.raw)
	}
	s.verify(ch, s.codeAt(secret, 1)).want(t, 400, "challenge_invalid") // the challenge is spent
	s.verify(s.login("bob").ChallengeToken, code).want(t, 400, "invalid_code")
	s.verify(s.login("bob").ChallengeToken, s.codeAt(secret, -1)).want(t, 400, "invalid_code")

	s.verify(s.login("bob").ChallengeToken, strings.ToLower(recovery[0])).want(t, 200, "")
	s.verify(s.login("bob").ChallengeToken, recovery[0]).want(t, 400, "invalid_code")
	if n, _ := store.CountRecoveryCodes("u-bob"); n != 9 {
		t.Errorf("%d recovery codes left, want 9", n)
	}

	// Many logins racing with the same code: exactly one wins.
	s.advance(time.Minute)
	for name, code := range map[string]string{"authenticator": s.codeAt(secret, 0), "recovery": recovery[1]} {
		var won atomic.Int32
		var wg sync.WaitGroup
		for range 8 {
			ch := s.login("bob").ChallengeToken
			wg.Add(1)
			go func() {
				defer wg.Done()
				if s.verify(ch, code).code == 200 {
					won.Add(1)
				}
			}()
		}
		wg.Wait()
		if won.Load() != 1 {
			t.Errorf("%s code accepted %d times", name, won.Load())
		}
	}
}

func TestTOTP_GuessingIsCutShort(t *testing.T) {
	s := newTOTPServer(t)
	secret, _, recovery := s.enrolled("bob")
	s.advance(time.Minute)

	ch := s.login("bob").ChallengeToken
	for range 4 {
		s.verify(ch, s.wrongCode(secret)).want(t, 400, "invalid_code")
	}
	s.verify(ch, s.wrongCode(secret)).want(t, 400, "challenge_invalid")
	s.verify(ch, s.codeAt(secret, 0)).want(t, 400, "challenge_invalid")

	// A new challenge doesn't give new guesses, and the right code is refused
	// as well, or the lock would tell a guesser when they got it.
	ch = s.login("bob").ChallengeToken
	if r := s.verify(ch, s.codeAt(secret, 0)).want(t, 429, "totp_locked"); r.RetryAfter < 1 || r.RetryAfter > 60 {
		t.Errorf("retry_after = %d", r.RetryAfter)
	}
	// The owner still gets in with a recovery code.
	s.verify(ch, recovery[0]).want(t, 200, "")

	// After the lock one more wrong code locks for longer.
	s.advance(61 * time.Second)
	ch = s.login("bob").ChallengeToken
	s.verify(ch, s.wrongCode(secret)).want(t, 400, "invalid_code")
	if r := s.verify(ch, s.codeAt(secret, 0)).want(t, 429, "totp_locked"); r.RetryAfter <= 60 {
		t.Errorf("second lock is no longer than the first: %d", r.RetryAfter)
	}
	s.advance(121 * time.Second)
	s.verify(ch, s.codeAt(secret, 0)).want(t, 200, "")

	// Success clears the count.
	s.advance(time.Minute)
	ch = s.login("bob").ChallengeToken
	s.verify(ch, s.wrongCode(secret)).want(t, 400, "invalid_code")
	s.verify(ch, s.codeAt(secret, 0)).want(t, 200, "")

	// Made-up recovery codes use up a challenge as well.
	ch = s.login("bob").ChallengeToken
	for range 4 {
		s.verify(ch, "AAAAA-AAAAA-AAAAA-AAAAA").want(t, 400, "invalid_code")
	}
	s.verify(ch, "AAAAA-AAAAA-AAAAA-AAAAA").want(t, 400, "challenge_invalid")
	s.verify(ch, recovery[1]).want(t, 400, "challenge_invalid")
}

func TestTOTP_AddressLimit(t *testing.T) {
	s := newTOTPServer(t)
	last := 0
	for range 31 {
		w := httptest.NewRecorder()
		s.router.ServeHTTP(w, httptest.NewRequest("POST", "/api/auth/totp/verify", strings.NewReader(`{"challenge_token":"x","code":"000000"}`)))
		last = w.Code
	}
	if last != http.StatusTooManyRequests {
		t.Errorf("31st attempt in a minute got %d", last)
	}
}

func TestLoginAddressLimit(t *testing.T) {
	s := newTOTPServer(t)
	post := func(path string) int {
		w := httptest.NewRecorder()
		s.router.ServeHTTP(w, httptest.NewRequest("POST", path, strings.NewReader(`{"username":"root","password":"wrong"}`)))
		return w.Code
	}
	for i := range 20 {
		if code := post("/api/auth/login"); code != 401 {
			t.Fatalf("attempt %d got %d", i+1, code)
		}
	}
	if code := post("/api/auth/login"); code != http.StatusTooManyRequests {
		t.Errorf("21st attempt in a minute got %d", code)
	}
	// The second step has an allowance of its own.
	if code := post("/api/auth/totp/verify"); code != 400 {
		t.Errorf("second step got %d", code)
	}
}

// closed reports whether the server hangs up on conn.
func closed(conn *websocket.Conn) bool {
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, _, err := conn.ReadMessage()
	ne, ok := err.(interface{ Timeout() bool })
	return err != nil && !(ok && ne.Timeout())
}

func TestAdminUserChangesEndSessions(t *testing.T) {
	s := newTOTPServer(t)
	srv := httptest.NewServer(s.router)
	defer srv.Close()
	_, admin, _ := s.enrolled("root")
	secret, bob, _ := s.enrolled("bob")

	// Unrelated edits leave the session alone.
	s.call("PUT", "/api/users/u-bob", admin, gin.H{"display_name": "Bob"}).want(t, 200, "")
	s.call("GET", "/api/auth/me", bob, nil).want(t, 200, "")

	conn, _ := s.dial(srv, "/ws/chat", bob)
	s.call("PUT", "/api/users/u-bob", admin, gin.H{"password": totpPassword}).want(t, 200, "")
	s.call("GET", "/api/auth/me", bob, nil).want(t, 401, "unauthorized")
	if !closed(conn) {
		t.Error("a socket survived the password reset")
	}

	signIn := func() string {
		s.advance(time.Minute)
		return s.verify(s.login("bob").ChallengeToken, s.codeAt(secret, 0)).want(t, 200, "").Token
	}
	conn, _ = s.dial(srv, "/ws/chat", signIn())
	s.call("PUT", "/api/users/u-bob", admin, gin.H{"status": "disabled"}).want(t, 200, "")
	if !closed(conn) {
		t.Error("a socket survived disabling the user")
	}
	s.call("PUT", "/api/users/u-bob", admin, gin.H{"status": "active"}).want(t, 200, "")
	conn, _ = s.dial(srv, "/ws/chat", signIn())
	s.call("DELETE", "/api/users/u-bob", admin, nil).want(t, 200, "")
	if !closed(conn) {
		t.Error("a socket survived deleting the user")
	}
}

func TestSSOAdoptionDropsLocalSecondFactor(t *testing.T) {
	s := newTOTPServer(t)
	s.enrolled("bob")
	if err := store.UpdateUser("u-bob", map[string]any{"email": "bob@example.com"}); err != nil {
		t.Fatal(err)
	}
	u, err := auth.ResolveOIDCUser(&auth.OIDCIdentity{Subject: "sub-1", Email: "bob@example.com", EmailVerified: true}, model.OIDCSettings{})
	if err != nil || u.ID != "u-bob" || u.AuthSource != model.AuthSourceOIDC || u.PasswordHash != "" {
		t.Fatalf("adopted user: %+v %v", u, err)
	}
	totp, err := store.GetUserTOTP(store.DB, "u-bob")
	codes, _ := store.CountRecoveryCodes("u-bob")
	if err != nil || totp != nil || codes != 0 {
		t.Errorf("left behind: totp=%v codes=%d %v", totp, codes, err)
	}
}

func TestTOTP_ChallengesExpireWithTimeAndPassword(t *testing.T) {
	s := newTOTPServer(t)
	ch := s.login("bob")
	s.advance(11 * time.Minute)
	s.enroll(ch.ChallengeToken, s.codeAt(ch.Enrollment.Secret, 0)).want(t, 400, "challenge_invalid")

	secret, token, _ := s.enrolled("bob")
	s.advance(time.Minute)
	ch = s.login("bob")
	s.call("PUT", "/api/auth/password", token, gin.H{"current_password": totpPassword, "new_password": "another password"}).want(t, 200, "")
	s.verify(ch.ChallengeToken, s.codeAt(secret, 0)).want(t, 400, "challenge_invalid")

	// Unfinished logins don't pile up.
	for range 15 {
		s.login("root")
	}
	var n int64
	store.DB.Model(&model.LoginChallenge{}).Where("user_id = ?", "u-root").Count(&n)
	if n != 10 {
		t.Errorf("%d open challenges, want 10", n)
	}

	ch = s.login("root")
	if err := store.UpdateUser("u-root", map[string]any{"status": model.UserStatusDisabled}); err != nil {
		t.Fatal(err)
	}
	s.enroll(ch.ChallengeToken, s.codeAt(ch.Enrollment.Secret, 0)).want(t, 400, "challenge_invalid")
}

func TestTOTP_AdminReset(t *testing.T) {
	s := newTOTPServer(t)
	srv := httptest.NewServer(s.router)
	defer srv.Close()
	_, admin, _ := s.enrolled("root")
	secret, bob, _ := s.enrolled("bob")
	if err := store.CreateAPIKey(&model.APIKey{ID: "k", Name: "k", OwnerUserID: "u-bob", KeyHash: middleware.HashAPIKey("tlat_k"),
		Permission: model.APIKeyReadonly, Status: "active"}); err != nil {
		t.Fatal(err)
	}
	sockets := map[string]*websocket.Conn{}
	for _, path := range []string{"/ws/chat", "/ws/terminal"} {
		conn, typ := s.dial(srv, path, bob)
		if typ != "auth_ok" {
			t.Fatalf("%s: %s", path, typ)
		}
		sockets[path] = conn
	}
	verifier := "a-verifier-that-never-leaves-the-cli-process"
	sum := sha256.Sum256([]byte(verifier))
	cli := s.call("POST", "/api/auth/cli/authorize", bob, gin.H{"redirect_uri": "http://127.0.0.1:5000/callback",
		"code_challenge": base64.RawURLEncoding.EncodeToString(sum[:])}).want(t, 200, "")
	pending := s.login("bob")

	s.call("POST", "/api/users/u-root/reset-totp", bob, nil).want(t, 403, "forbidden")
	s.call("POST", "/api/users/u-bob/reset-totp", "", nil).want(t, 401, "unauthorized")
	s.call("POST", "/api/users/u-bob/reset-totp", "tlat_k", nil).want(t, 401, "unauthorized")
	s.call("POST", "/api/users/u-root/reset-totp", admin, nil).want(t, 409, "conflict")
	s.call("POST", "/api/users/nobody/reset-totp", admin, nil).want(t, 404, "not_found")
	s.call("GET", "/api/auth/me", bob, nil).want(t, 200, "") // so far nothing happened
	if r := s.call("GET", "/api/users", admin, nil); strings.Count(r.raw, `"totp_enabled":true`) != 2 {
		t.Errorf("user list: %s", r.raw)
	}

	s.call("POST", "/api/users/u-bob/reset-totp", admin, nil).want(t, 200, "")

	s.call("GET", "/api/auth/me", bob, nil).want(t, 401, "unauthorized")
	s.call("GET", "/api/auth/me", admin, nil).want(t, 200, "")
	for path, conn := range sockets {
		if !closed(conn) {
			t.Errorf("%s survived the reset", path)
		}
	}
	s.call("POST", "/api/auth/cli/exchange", "", gin.H{"code": cli.Code, "code_verifier": verifier}).want(t, 401, "unauthorized")
	s.verify(pending.ChallengeToken, s.codeAt(secret, 1)).want(t, 400, "challenge_invalid")
	s.call("GET", "/api/v1/nodes", "tlat_k", nil).want(t, 200, "") // API keys are separate credentials
	if n, _ := store.CountRecoveryCodes("u-bob"); n != 0 {
		t.Errorf("%d recovery codes survived", n)
	}

	var audits []model.AuditLog
	store.DB.Find(&audits)
	if len(audits) != 1 || audits[0].Actor != "root" || audits[0].UserID != "u-root" || audits[0].Command != "[two-factor reset] user bob" {
		t.Errorf("audit log: %+v", audits)
	}
	if b, _ := json.Marshal(audits); strings.Contains(string(b), secret) {
		t.Error("the audit log holds the secret")
	}

	fresh, bob, _ := s.enrolled("bob")
	if fresh == secret {
		t.Error("the old secret came back")
	}

	// Account events are for admins, not for a member who may see every node.
	if err := store.DB.Create(&model.Grant{ID: "g", SubjectType: model.SubjectUser, SubjectID: "u-bob",
		ObjectType: model.ObjectAll, Level: model.LevelViewer}).Error; err != nil {
		t.Fatal(err)
	}
	if err := store.CreateAuditLog(&model.AuditLog{NodeID: "n", Command: "uptime"}); err != nil {
		t.Fatal(err)
	}
	r := s.call("GET", "/api/audit-logs", bob, nil).want(t, 200, "")
	if strings.Contains(r.raw, "two-factor") || !strings.Contains(r.raw, "uptime") {
		t.Errorf("member sees: %s", r.raw)
	}
	if r := s.call("GET", "/api/audit-logs", admin, nil).want(t, 200, ""); !strings.Contains(r.raw, "[two-factor reset] user bob") {
		t.Errorf("admin sees: %s", r.raw)
	}
}

func TestTOTP_RebindAndNewRecoveryCodes(t *testing.T) {
	s := newTOTPServer(t)
	old, token, recovery := s.enrolled("root")
	reauth := func(path, password, code string) totpReply {
		return s.call("POST", "/api/auth/totp/"+path, token, gin.H{"password": password, "code": code})
	}
	for _, path := range []string{"rebind", "recovery-codes"} {
		reauth(path, "wrong", recovery[0]).want(t, 403, "wrong_password")
		reauth(path, totpPassword, "AAAAA-AAAAA-AAAAA-AAAAA").want(t, 400, "invalid_code")
	}

	s.advance(time.Minute)
	codes := reauth("recovery-codes", totpPassword, s.codeAt(old, 0)).want(t, 200, "").RecoveryCodes
	if len(codes) != 10 {
		t.Fatalf("got %d codes", len(codes))
	}
	s.verify(s.login("root").ChallengeToken, recovery[0]).want(t, 400, "invalid_code")

	// Lost the phone: a recovery code is enough to move to a new one.
	ch := reauth("rebind", totpPassword, codes[0]).want(t, 200, "")
	if ch.Enrollment == nil || ch.Enrollment.Secret == old {
		t.Fatalf("want a new secret: %s", ch.raw)
	}
	s.advance(time.Minute)
	s.verify(s.login("root").ChallengeToken, s.codeAt(old, 0)).want(t, 200, "") // the old one is in force until then
	done := s.enroll(ch.ChallengeToken, s.codeAt(ch.Enrollment.Secret, 0)).want(t, 200, "")
	s.call("GET", "/api/auth/me", token, nil).want(t, 401, "unauthorized")
	s.call("GET", "/api/auth/me", done.Token, nil).want(t, 200, "")
	s.advance(time.Minute)
	login := s.login("root").ChallengeToken
	s.verify(login, s.codeAt(old, 0)).want(t, 400, "invalid_code")
	s.verify(login, codes[1]).want(t, 400, "invalid_code")
	s.verify(login, s.codeAt(ch.Enrollment.Secret, 0)).want(t, 200, "")

	if r := s.call("GET", "/api/auth/totp", done.Token, nil).want(t, 200, ""); !r.Enabled || r.Remaining != 10 {
		t.Errorf("status: %s", r.raw)
	}
	// There is no way to just turn it off.
	s.call("DELETE", "/api/auth/totp", done.Token, nil).want(t, 404, "")
}

func TestTOTP_OtherWaysInStillWork(t *testing.T) {
	s := newTOTPServer(t)
	// Single sign-on: no second factor of ours, whether or not one is enrolled.
	oidc, _, err := middleware.GenerateToken(&model.User{ID: "u-bob"}, middleware.AuthMethodOIDC)
	if err != nil {
		t.Fatal(err)
	}
	s.call("GET", "/api/auth/me", oidc, nil).want(t, 200, "")

	// A session from before the upgrade may rest on a password alone.
	legacy, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"user_id": "u-bob", "username": "bob", "role": "member", "iss": "tolato",
		"exp": time.Now().Add(time.Hour).Unix()}).SignedString([]byte(middleware.JWTSecret))
	if err != nil {
		t.Fatal(err)
	}
	s.call("GET", "/api/auth/me", legacy, nil).want(t, 401, "unauthorized")

	// `tolato auth login`: approve in a real session, collect a working key.
	_, token, _ := s.enrolled("bob")
	verifier := "a-verifier-that-never-leaves-the-cli-process"
	sum := sha256.Sum256([]byte(verifier))
	cli := s.call("POST", "/api/auth/cli/authorize", token, gin.H{"redirect_uri": "http://127.0.0.1:5000/callback",
		"code_challenge": base64.RawURLEncoding.EncodeToString(sum[:])}).want(t, 200, "")
	r := s.call("POST", "/api/auth/cli/exchange", "", gin.H{"code": cli.Code, "code_verifier": verifier}).want(t, 200, "")
	var key struct {
		APIKey string `json:"api_key"`
	}
	_ = json.Unmarshal([]byte(r.raw), &key)
	s.call("GET", "/api/v1/nodes", key.APIKey, nil).want(t, 200, "")
}

func TestTOTP_EncryptKeyChange(t *testing.T) {
	s := newTOTPServer(t)
	secret, _, recovery := s.enrolled("bob")

	// Replaced outright: codes can't be checked, and that is a server fault, not
	// a wrong code. Recovery codes don't depend on the key.
	s.useKey("new-key")
	s.advance(time.Minute)
	ch := s.login("bob").ChallengeToken
	s.verify(ch, s.codeAt(secret, 0)).want(t, 500, "internal_error")
	s.verify(ch, recovery[0]).want(t, 200, "")

	// Rotated properly: works, and the next login moves the secret over.
	s.useKey("new-key", totpKey)
	s.verify(s.login("bob").ChallengeToken, s.codeAt(secret, 0)).want(t, 200, "")
	s.useKey("new-key")
	s.advance(time.Minute)
	s.verify(s.login("bob").ChallengeToken, s.codeAt(secret, 0)).want(t, 200, "")
}

// A database from the previous release gains the new column and tables, keeps
// its users, and sends them to enroll.
func TestTOTP_UpgradesExistingDatabase(t *testing.T) {
	s := newTOTPServer(t)
	for _, stmt := range []string{
		"DROP TABLE user_totp", "DROP TABLE totp_recovery_codes", "DROP TABLE login_challenges",
		"ALTER TABLE users DROP COLUMN session_epoch",
	} {
		if err := store.DB.Exec(stmt).Error; err != nil {
			t.Fatal(err)
		}
	}
	for range 2 { // the second start must be a no-op
		if sqlDB, err := store.DB.DB(); err == nil {
			sqlDB.Close()
		}
		if err := store.InitDB(s.dsn); err != nil {
			t.Fatal(err)
		}
	}
	_, token, _ := s.enrolled("root")
	s.call("GET", "/api/auth/me", token, nil).want(t, 200, "")

	if err := store.DeleteUserCascade("u-root"); err != nil {
		t.Fatal(err)
	}
	for _, m := range []any{&model.UserTOTP{}, &model.TOTPRecoveryCode{}, &model.LoginChallenge{}} {
		var n int64
		if store.DB.Model(m).Count(&n); n != 0 {
			t.Errorf("%T: %d rows outlive the user", m, n)
		}
	}
}
