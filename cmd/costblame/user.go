package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/prem0x01/costblame/internal/auth"
	"github.com/prem0x01/costblame/internal/config"
	sqlitestore "github.com/prem0x01/costblame/internal/store/sqlite"
)

// userCmd groups account maintenance that works without signing in. It is the
// recovery path when the only administrator has lost their password, so it acts
// directly on the database and needs shell access to the host.
func userCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "user", Short: "Manage user accounts"}
	cmd.AddCommand(resetPasswordCmd())
	return cmd
}

func resetPasswordCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "reset-password <username>",
		Short: "Set a new password for a user and sign them out everywhere",
		Long: "Reads the new password from the first line of standard input, so it never\n" +
			"appears in the process list or shell history:\n\n" +
			"  read -rs PW && printf '%s\\n' \"$PW\" | costblame user reset-password alice",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := config.Load(cfgFile)
			if err != nil {
				return fmt.Errorf("loading config: %w", err)
			}
			store, err := sqlitestore.New(cfg.Database.DSN)
			if err != nil {
				return fmt.Errorf("opening store: %w", err)
			}
			defer store.Close()
			ctx := context.Background()
			if err := store.Migrate(ctx); err != nil {
				return fmt.Errorf("running migrations: %w", err)
			}

			line, err := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
			if err != nil && line == "" {
				return errors.New("no password on standard input")
			}
			return resetPassword(ctx, store, args[0], strings.TrimRight(line, "\r\n"))
		},
	}
}

func resetPassword(ctx context.Context, store auth.Store, username, password string) error {
	u, err := store.UserByUsername(ctx, username)
	if errors.Is(err, auth.ErrUserNotFound) {
		return fmt.Errorf("no user named %q", username)
	}
	if err != nil {
		return err
	}
	if err := auth.ValidatePassword(password, u.Username); err != nil {
		return err
	}
	hash, err := auth.HashPassword(password)
	if err != nil {
		return err
	}
	if err := store.SetPasswordHash(ctx, u.ID, hash); err != nil {
		return err
	}
	if _, err := store.DeleteUserSessions(ctx, u.ID, ""); err != nil {
		return err
	}
	return store.AppendAudit(ctx, auth.AuditEvent{
		At: time.Now().UTC(), ActorName: "cli", Action: auth.ActionPasswordReset, Target: u.Username,
		Detail: "reset from the command line",
	})
}
