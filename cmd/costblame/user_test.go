package main

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/prem0x01/costblame/internal/auth"
	sqlitestore "github.com/prem0x01/costblame/internal/store/sqlite"
)

func TestResetPassword(t *testing.T) {
	f, _ := os.CreateTemp("", "costblame-cli-*.db")
	f.Close()
	t.Cleanup(func() { os.Remove(f.Name()) })
	store, err := sqlitestore.New(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	old, _ := auth.HashPassword("the old passphrase")
	u := auth.User{ID: uuid.NewString(), Username: "alice", PasswordHash: old, Role: auth.RoleAdmin, CreatedAt: time.Now().UTC()}
	if err := store.CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	svc := auth.NewService(store, auth.Config{})
	tok, _, err := svc.Login(ctx, "alice", "the old passphrase", "127.0.0.1", "test")
	if err != nil {
		t.Fatal(err)
	}

	if err := resetPassword(ctx, store, "alice", "short"); err == nil {
		t.Error("a weak password was accepted")
	}
	if err := resetPassword(ctx, store, "nobody", "a perfectly fine passphrase"); err == nil {
		t.Error("an unknown user was accepted")
	}
	if err := resetPassword(ctx, store, "alice", "a perfectly fine passphrase"); err != nil {
		t.Fatal(err)
	}

	if _, err := svc.Authenticate(ctx, tok); err == nil {
		t.Error("the old session survived a password reset")
	}
	if _, _, err := svc.Login(ctx, "alice", "the old passphrase", "127.0.0.1", "test"); err == nil {
		t.Error("the old password still works")
	}
	if _, _, err := svc.Login(ctx, "alice", "a perfectly fine passphrase", "127.0.0.1", "test"); err != nil {
		t.Errorf("the new password does not work: %v", err)
	}
	events, _, _ := store.ListAudit(ctx, 10, 0)
	var found bool
	for _, e := range events {
		found = found || (e.Action == auth.ActionPasswordReset && e.Target == "alice")
		if strings.Contains(e.Detail, "passphrase") {
			t.Errorf("a password reached the audit log: %q", e.Detail)
		}
	}
	if !found {
		t.Error("the reset was not audited")
	}
}
