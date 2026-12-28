package store

import (
	"bytes"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/momaek/tolato/server/internal/model"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func TestSecretsEqual(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want bool
	}{{"abc", "abc", true}, {"abc", "abd", false}, {"abc", "ab", false}, {"", "", false}, {"abc", "", false}, {"", "abc", false}} {
		if got := SecretsEqual(tc.a, tc.b); got != tc.want {
			t.Errorf("SecretsEqual(%q, %q) = %v", tc.a, tc.b, got)
		}
	}
}

func TestNewAgentSecret(t *testing.T) {
	a, err := NewAgentSecret()
	b, err2 := NewAgentSecret()
	if err != nil || err2 != nil || a == b || len(a) != 43 {
		t.Fatalf("weak secrets: %d and %d characters, equal=%v", len(a), len(b), a == b)
	}
}

// testSchema creates an empty schema, dropped after the test, and returns a DSN
// whose connections live in it.
func testSchema(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("TOLATO_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set TOLATO_TEST_POSTGRES_DSN to a disposable PostgreSQL database")
	}
	admin, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	ns := fmt.Sprintf("tolato_secret_%d", time.Now().UnixNano())
	if err := admin.Exec("CREATE SCHEMA " + ns).Error; err != nil {
		t.Fatal(err)
	}
	old := DB
	t.Cleanup(func() {
		if DB != nil && DB != old {
			if sqlDB, err := DB.DB(); err == nil {
				sqlDB.Close()
			}
		}
		DB = old
		admin.Exec("DROP SCHEMA " + ns + " CASCADE")
		if sqlDB, err := admin.DB(); err == nil {
			sqlDB.Close()
		}
	})
	return dsn + " search_path=" + ns
}

func createNode(t *testing.T, id, secret string) {
	t.Helper()
	if err := DB.Create(&model.Node{ID: id, Name: id, AgentSecret: secret}).Error; err != nil {
		t.Fatal(err)
	}
}

func wantAuth(t *testing.T, node, secret string, ok bool) string {
	t.Helper()
	n, committed, err := AuthenticateNode(node, secret)
	if ok && (err != nil || n.ID != node || n.AgentSecret != secret) {
		t.Fatalf("credentials refused: %v", err)
	}
	if !ok && (!errors.Is(err, ErrNodeAuth) || n != nil) {
		t.Fatalf("want ErrNodeAuth, got %v", err)
	}
	return committed
}

func stage(t *testing.T, node string, ttl time.Duration) model.AgentRotatePayload {
	t.Helper()
	r, _, ok, err := StageSecretRotation(node, ttl)
	if err != nil || !ok {
		t.Fatalf("could not stage: ok=%v err=%v", ok, err)
	}
	return r
}

// A database from before rotation existed: no pending columns, and NULLs in
// them after the migration.
func TestInitDBAddsRotationColumnsIdempotently(t *testing.T) {
	dsn := testSchema(t)
	if err := InitDB(dsn); err != nil {
		t.Fatal(err)
	}
	for _, col := range []string{"pending_agent_secret", "secret_rotation_id", "secret_rotation_expires_at"} {
		if err := DB.Exec("ALTER TABLE nodes DROP COLUMN " + col).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := DB.Exec("INSERT INTO nodes (id, name, agent_secret, status) VALUES ('old', 'old', 'old-secret', 'online')").Error; err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if sqlDB, err := DB.DB(); err == nil {
			sqlDB.Close()
		}
		if err := InitDB(dsn); err != nil {
			t.Fatalf("run %d: %v", i, err)
		}
	}
	wantAuth(t, "old", "old-secret", true)
	r := stage(t, "old", time.Minute)
	if wantAuth(t, "old", r.Secret, true) != r.RotationID {
		t.Fatal("rotation did not commit on a migrated row")
	}
}

func TestNodeAuthentication(t *testing.T) {
	if err := InitDB(testSchema(t)); err != nil {
		t.Fatal(err)
	}
	createNode(t, "a", "secret-a")
	createNode(t, "blank", "")
	wantAuth(t, "a", "secret-a", true)
	wantAuth(t, "a", "secret-b", false)
	wantAuth(t, "a", "", false)
	wantAuth(t, "blank", "", false)
	wantAuth(t, "missing", "secret-a", false)

	// A database failure must not read as wrong credentials.
	sqlDB, _ := DB.DB()
	sqlDB.Close()
	if _, _, err := AuthenticateNode("a", "secret-a"); err == nil || errors.Is(err, ErrNodeAuth) {
		t.Fatalf("want a database error, got %v", err)
	}
}

func TestSecretRotationLifecycle(t *testing.T) {
	if err := InitDB(testSchema(t)); err != nil {
		t.Fatal(err)
	}
	createNode(t, "a", "first")

	// Staging changes nothing for the current secret, and is exclusive.
	r := stage(t, "a", time.Minute)
	if wantAuth(t, "a", "first", true) != "" {
		t.Fatal("the current secret committed a rotation")
	}
	if _, _, ok, err := StageSecretRotation("a", time.Minute); ok || err != nil {
		t.Fatalf("second rotation staged over the first: %v", err)
	}

	// Presenting the new one commits, once, and kills the old one.
	if got := wantAuth(t, "a", r.Secret, true); got != r.RotationID {
		t.Fatalf("committed %q, want %q", got, r.RotationID)
	}
	if got := wantAuth(t, "a", r.Secret, true); got != "" {
		t.Fatal("rotation committed twice")
	}
	wantAuth(t, "a", "first", false)
	if ok, err := IsCurrentSecret("a", "first"); ok || err != nil {
		t.Fatalf("retired secret still current: %v", err)
	}
	if ok, _ := CancelSecretRotation("a", r.RotationID); ok {
		t.Fatal("cancelled a committed rotation")
	}

	// Cancelled: the new secret is worthless, a stale id cancels nothing.
	c := stage(t, "a", time.Minute)
	if ok, _ := CancelSecretRotation("a", r.RotationID); ok {
		t.Fatal("a stale rotation id cancelled the current one")
	}
	if ok, err := CancelSecretRotation("a", c.RotationID); !ok || err != nil {
		t.Fatalf("cancel failed: %v", err)
	}
	wantAuth(t, "a", c.Secret, false)
	wantAuth(t, "a", r.Secret, true)

	// Expired: refused, erased, and no obstacle to the next one.
	x := stage(t, "a", -time.Second)
	wantAuth(t, "a", x.Secret, false)
	n, err := GetNodeByID("a")
	if err != nil || n.PendingAgentSecret != "" || n.SecretRotationID != "" || n.SecretRotationExpiresAt != nil {
		t.Fatalf("expired rotation left behind (err=%v)", err)
	}
	stage(t, "a", -time.Second)
	y := stage(t, "a", time.Minute)
	wantAuth(t, "a", y.Secret, true)
	wantAuth(t, "a", r.Secret, false)

	if _, _, ok, err := StageSecretRotation("missing", time.Minute); ok || err != nil {
		t.Fatalf("staged for a node that does not exist: %v", err)
	}
}

func TestSecretRotationRaces(t *testing.T) {
	if err := InitDB(testSchema(t)); err != nil {
		t.Fatal(err)
	}
	const n = 8
	each := func(f func(i int)) {
		var wg sync.WaitGroup
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func() { defer wg.Done(); f(i) }()
		}
		wg.Wait()
	}

	createNode(t, "stage", "first")
	var mu sync.Mutex
	var staged []model.AgentRotatePayload
	each(func(int) {
		r, _, ok, err := StageSecretRotation("stage", time.Minute)
		if err != nil {
			t.Error(err)
		}
		if ok {
			mu.Lock()
			staged = append(staged, r)
			mu.Unlock()
		}
	})
	if len(staged) != 1 {
		t.Fatalf("%d concurrent rotations staged, want 1", len(staged))
	}

	// Every handshake with the new secret gets in; one of them commits.
	commits := 0
	each(func(int) {
		_, committed, err := AuthenticateNode("stage", staged[0].Secret)
		if err != nil {
			t.Error(err)
		}
		if committed != "" {
			mu.Lock()
			commits++
			mu.Unlock()
		}
	})
	if commits != 1 {
		t.Fatalf("%d handshakes committed, want 1", commits)
	}

	// Cancel against commit: exactly one wins, and exactly one secret survives.
	for i := 0; i < 20; i++ {
		id := fmt.Sprintf("race-%d", i)
		createNode(t, id, "first")
		r := stage(t, id, time.Minute)
		var cancelled bool
		var authErr error
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); cancelled, _ = CancelSecretRotation(id, r.RotationID) }()
		go func() { defer wg.Done(); _, _, authErr = AuthenticateNode(id, r.Secret) }()
		wg.Wait()
		if cancelled == (authErr == nil) {
			t.Fatalf("cancelled=%v, handshake error=%v", cancelled, authErr)
		}
		wantAuth(t, id, "first", cancelled)
		wantAuth(t, id, r.Secret, !cancelled)
	}
}

// gorm logs failed and slow statements; their arguments include credentials.
func TestDatabaseLogOmitsArguments(t *testing.T) {
	if err := InitDB(testSchema(t)); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	DB.Logger = newLogger(log.New(&out, "", 0))
	if _, err := GetRegistrationToken("hunter2"); err == nil {
		t.Fatal("unknown token accepted")
	}
	createNode(t, "dup", "hunter2")
	if err := DB.Create(&model.Node{ID: "dup", Name: "dup", AgentSecret: "hunter2"}).Error; err == nil {
		t.Fatal("duplicate id accepted")
	}
	got := out.String()
	if !strings.Contains(got, "registration_tokens") || !strings.Contains(got, `INSERT INTO "nodes"`) {
		t.Fatalf("statements not logged, test proves nothing:\n%s", got)
	}
	if strings.Contains(got, "hunter2") {
		t.Fatalf("credential in the database log:\n%s", got)
	}
}
