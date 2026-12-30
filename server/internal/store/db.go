package store

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/momaek/tolato/server/internal/model"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// DB is the global database instance.
var DB *gorm.DB

// newLogger is gorm's default logger, except that it prints statements with
// their placeholders. The default interpolates the arguments, so a slow query,
// a failed insert or a mere "record not found" would log node secrets and
// registration tokens.
func newLogger(w logger.Writer) logger.Interface {
	return logger.New(w, logger.Config{
		SlowThreshold:        200 * time.Millisecond,
		LogLevel:             logger.Warn,
		Colorful:             true,
		ParameterizedQueries: true,
	})
}

// InitDB initializes the database connection and runs migrations.
func InitDB(dsn string) error {
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{
		Logger: newLogger(log.New(os.Stdout, "\r\n", log.LstdFlags)),
	})
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}

	// Auto-migrate all models
	if err := db.AutoMigrate(
		&model.User{},
		&model.UserTOTP{},
		&model.TOTPRecoveryCode{},
		&model.LoginChallenge{},
		&model.UserGroup{},
		&model.UserGroupMember{},
		&model.NodeGroup{},
		&model.NodeGroupMember{},
		&model.Grant{},
		&model.Conversation{},
		&model.Message{},
		&model.Node{},
		&model.RegistrationToken{},
		&model.AuditLog{},
		&model.Setting{},
		&model.APIKey{},
	); err != nil {
		return fmt.Errorf("auto migrate: %w", err)
	}

	DB = db

	// One-time cleanup of the retired NodeProbe schema. Runs after AutoMigrate
	// because the ALTER TABLEs below name `nodes` directly, and their IF EXISTS
	// covers only the column — on a fresh database, where AutoMigrate is what
	// creates the table, running this first fails with "relation does not exist".
	// Remove this block once all deployments have been migrated.
	if err := dropRemovedProbeSchema(db); err != nil {
		return err
	}

	if err := migrateAPIKeyPermissions(); err != nil {
		return fmt.Errorf("migrate api key permissions: %w", err)
	}

	// Initialize default settings
	initDefaultSettings()

	return nil
}

func dropRemovedProbeSchema(db *gorm.DB) error {
	stmts := []string{
		`DROP TABLE IF EXISTS probe_metrics`,
		`DROP TABLE IF EXISTS probe_alerts`,
		`DROP TABLE IF EXISTS probe_links`,
		`ALTER TABLE nodes DROP COLUMN IF EXISTS canvas_x`,
		`ALTER TABLE nodes DROP COLUMN IF EXISTS canvas_y`,
		`ALTER TABLE nodes DROP COLUMN IF EXISTS role`,
	}
	for _, s := range stmts {
		if err := db.Exec(s).Error; err != nil {
			return fmt.Errorf("drop removed probe schema (%s): %w", s, err)
		}
	}
	return nil
}

func initDefaultSettings() {
	defaults := map[string]any{
		"llm.api_base_url":            "",
		"llm.api_key":                 "",
		"llm.default_model":           "",
		"llm.max_rounds":              20,
		"llm.temperature":             0.7,
		"security.confirm_enabled":    true,
		"security.sensitive_keywords": []string{"rm -rf", "reboot", "shutdown", "mkfs", "dd if=", ":(){ :|:& };:"},
		"security.command_blacklist":  []string{},
		"agent.heartbeat_interval":    30,
		"agent.command_timeout":       60,
		"chat.context_rounds":         20,
		"chat.output_truncate_lines":  100,
		"chat.custom_system_prompt":   "",
	}

	for key, val := range defaults {
		var count int64
		DB.Model(&model.Setting{}).Where("key = ?", key).Count(&count)
		if count == 0 {
			jsonVal, _ := json.Marshal(val)
			DB.Create(&model.Setting{
				Key:   key,
				Value: string(jsonVal),
			})
		}
	}
}
