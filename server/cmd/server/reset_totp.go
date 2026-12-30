package main

import (
	"errors"
	"flag"
	"fmt"

	"github.com/momaek/tolato/server/internal/config"
	"github.com/momaek/tolato/server/internal/model"
	"github.com/momaek/tolato/server/internal/store"
	"gorm.io/gorm"
)

// runResetTOTP is the way back in for someone who has lost both their
// authenticator and their recovery codes and has no other admin to ask. Being
// able to run it, with the database credentials in config.yaml, is the
// authorization. A running server notices by itself and needs no restart.
func runResetTOTP(args []string) error {
	fs := flag.NewFlagSet("reset-totp", flag.ContinueOnError)
	configPath := fs.String("config", "config.yaml", "path to config file")
	username := fs.String("username", "", "user whose two-factor authentication to reset")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if *username == "" || fs.NArg() > 0 {
		return errors.New("usage: tolato-server reset-totp -config <file> -username <name>")
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	if err := store.InitDB(cfg.Database.DSN); err != nil {
		return err
	}
	return resetTOTP(*username)
}

func resetTOTP(username string) error {
	u, err := store.GetUserByUsername(username)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return fmt.Errorf("no user named %q", username)
	}
	if err != nil {
		return err
	}
	if err := store.ResetTOTP(u.ID, &model.AuditLog{Actor: "server-cli", Source: "server-cli"}); err != nil {
		return err
	}
	fmt.Printf("Two-factor authentication of %q was reset and their sessions ended.\n"+
		"They will set up a new authenticator the next time they sign in with their password.\n"+
		"Until then the password alone is enough to do that, so have them sign in right away.\n"+
		"Their API keys still work; revoke them under Settings if they may have leaked.\n", username)
	return nil
}
