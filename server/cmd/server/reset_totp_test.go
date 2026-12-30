package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/momaek/tolato/server/internal/model"
	"github.com/momaek/tolato/server/internal/store"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func TestResetTOTPCommand(t *testing.T) {
	if err := runResetTOTP([]string{"-config", "nowhere.yaml"}); err == nil {
		t.Error("ran without a username")
	}

	dsn := os.Getenv("TOLATO_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set TOLATO_TEST_POSTGRES_DSN to a disposable PostgreSQL database")
	}
	admin, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	ns := fmt.Sprintf("tolato_reset_%d", time.Now().UnixNano())
	if err := admin.Exec("CREATE SCHEMA " + ns).Error; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		admin.Exec("DROP SCHEMA " + ns + " CASCADE")
		if sqlDB, err := admin.DB(); err == nil {
			sqlDB.Close()
		}
	})
	dsn += " search_path=" + ns
	cfg := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(cfg, []byte(fmt.Sprintf("database:\n  dsn: %q\n", dsn)), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := store.InitDB(dsn); err != nil {
		t.Fatal(err)
	}
	u := &model.User{ID: "u", Username: "admin", Role: model.RoleAdmin, Status: model.UserStatusActive}
	if err := store.CreateUser(u); err != nil {
		t.Fatal(err)
	}
	if err := store.ReplaceUserTOTP(store.DB, &model.UserTOTP{UserID: "u", SecretEnc: "v1:x"}, []string{"h"}); err != nil {
		t.Fatal(err)
	}

	if err := runResetTOTP([]string{"-config", cfg, "-username", "nobody"}); err == nil {
		t.Error("reset an unknown user")
	}
	if err := runResetTOTP([]string{"-config", cfg, "-username", "admin"}); err != nil {
		t.Fatal(err)
	}
	totp, err := store.GetUserTOTP(store.DB, "u")
	codes, _ := store.CountRecoveryCodes("u")
	after, _ := store.GetUserByID("u")
	if err != nil || totp != nil || codes != 0 || after.SessionEpoch != 1 {
		t.Errorf("after the reset: totp=%v codes=%d epoch=%d err=%v", totp, codes, after.SessionEpoch, err)
	}
	var audit model.AuditLog
	if err := store.DB.Take(&audit).Error; err != nil || audit.Source != "server-cli" {
		t.Errorf("audit: %+v %v", audit, err)
	}
	if sqlDB, err := store.DB.DB(); err == nil {
		sqlDB.Close()
	}
}
