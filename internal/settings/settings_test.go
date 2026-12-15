package settings_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prem0x01/costblame/internal/config"
	"github.com/prem0x01/costblame/internal/settings"
)

type memStore map[string]string

func (m memStore) GetSettings(_ context.Context, s string) (string, bool, error) {
	v, ok := m[s]
	return v, ok, nil
}
func (m memStore) PutSettings(_ context.Context, s, d, _ string, _ time.Time) error {
	m[s] = d
	return nil
}
func (m memStore) DeleteSettings(_ context.Context, s string) error { delete(m, s); return nil }

func newSvc(t *testing.T) (*settings.Service, memStore) {
	t.Helper()
	box, err := settings.LoadBox("")
	if err != nil {
		t.Fatal(err)
	}
	st := memStore{}
	return settings.NewService(st, box), st
}

func TestSave_EncryptsSecretsAndKeepsOnBlank(t *testing.T) {
	ctx := context.Background()
	svc, st := newSvc(t)
	if err := svc.Save(ctx, config.SecSlack, map[string]string{"bot_token": "xoxb-very-secret", "channel": "#ops"}, "admin"); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(st[config.SecSlack], "xoxb-very-secret") {
		t.Fatalf("the token is stored in plain text: %s", st[config.SecSlack])
	}
	// A blank secret means "unchanged"; an ordinary field is replaced.
	if err := svc.Save(ctx, config.SecSlack, map[string]string{"bot_token": "", "channel": "#alerts"}, "admin"); err != nil {
		t.Fatal(err)
	}
	got, _ := svc.Get(ctx, config.SecSlack)
	if got.Values["bot_token"] != "xoxb-very-secret" || got.Values["channel"] != "#alerts" {
		t.Errorf("values = %v", got.Values)
	}
	// The UI view never carries an ordinary secret.
	v, _ := svc.View(ctx, config.SecSlack)
	if _, leaked := v.Values["bot_token"]; leaked || !v.SecretSet["bot_token"] {
		t.Errorf("view = %+v", v)
	}
}

func TestView_RevealsOnlyWebhookSecrets(t *testing.T) {
	ctx := context.Background()
	svc, _ := newSvc(t)
	_ = svc.Save(ctx, config.SecGitHub, map[string]string{"webhook_secret": "hook-secret", "token": "ghp_token"}, "admin")
	v, _ := svc.View(ctx, config.SecGitHub)
	if v.Values["webhook_secret"] != "hook-secret" {
		t.Error("the webhook secret must be visible, the user pastes it into GitHub")
	}
	if _, leaked := v.Values["token"]; leaked {
		t.Error("the API token must never be shown again")
	}
}

func TestOpen_BoundToFieldAndKey(t *testing.T) {
	box, _ := settings.LoadBox("")
	sealed, _ := box.Seal("slack.bot_token", "secret")
	if _, err := box.Open("llm.api_key", sealed); err == nil {
		t.Error("a ciphertext was accepted for a different field")
	}
	other, _ := settings.LoadBox("")
	if _, err := other.Open("slack.bot_token", sealed); err == nil {
		t.Error("a ciphertext opened under a different key")
	}
}

func TestLostKey_ReportsUnreadableInsteadOfFailing(t *testing.T) {
	ctx := context.Background()
	svc, st := newSvc(t)
	_ = svc.Save(ctx, config.SecLLM, map[string]string{"provider": "anthropic", "api_key": "sk-1"}, "admin")
	box2, _ := settings.LoadBox("") // a new key, as if the key file was lost
	svc2 := settings.NewService(st, box2)
	got, err := svc2.Get(ctx, config.SecLLM)
	if err != nil {
		t.Fatal(err)
	}
	if got.Values["provider"] != "anthropic" || len(got.Unreadable) != 1 || got.Unreadable[0] != "api_key" {
		t.Errorf("got %+v", got)
	}
	v, _ := svc2.View(ctx, config.SecLLM)
	if !v.Unreadable["api_key"] {
		t.Error("the UI is not told the key needs re-entering")
	}
	// Saving without re-entering must drop the dead ciphertext, not keep it.
	_ = svc2.Save(ctx, config.SecLLM, map[string]string{"provider": "anthropic"}, "admin")
	if got, _ := svc2.Get(ctx, config.SecLLM); len(got.Unreadable) != 0 {
		t.Errorf("dead ciphertext kept: %+v", got)
	}
}

func TestOverlay_ConfigWinsAndLocksSection(t *testing.T) {
	ctx := context.Background()
	svc, _ := newSvc(t)
	_ = svc.Save(ctx, config.SecSlack, map[string]string{"bot_token": "ui-token", "channel": "#ui"}, "admin")
	_ = svc.Save(ctx, config.SecGitHub, map[string]string{"webhook_secret": "ui-secret", "deploy_workflows": "Deploy, release.yml"}, "admin")

	cfg := &config.Config{External: map[string]bool{config.SecSlack: true}}
	cfg.Notify.Slack.BotToken, cfg.Notify.Slack.Channel = "file-token", "#file"
	if _, err := svc.Overlay(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Notify.Slack.BotToken != "file-token" || cfg.Notify.Slack.Channel != "#file" {
		t.Errorf("the UI overrode the config file: %+v", cfg.Notify.Slack)
	}
	if cfg.Sources.GitHub.WebhookSecret != "ui-secret" || len(cfg.Sources.GitHub.DeployWorkflows) != 2 {
		t.Errorf("github not applied: %+v", cfg.Sources.GitHub)
	}
}

func TestKeyFile_CreatedPrivateAndStable(t *testing.T) {
	t.Setenv(settings.KeyEnv, "")
	path := filepath.Join(t.TempDir(), "sub", "costblame.key")
	b1, err := settings.LoadBox(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("key file: %v %v", fi, err)
	}
	sealed, _ := b1.Seal("f", "x")
	b2, _ := settings.LoadBox(path)
	if got, err := b2.Open("f", sealed); err != nil || got != "x" {
		t.Errorf("the key changed between loads: %v", err)
	}
}

func TestKeyFromEnv(t *testing.T) {
	t.Setenv(settings.KeyEnv, "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=") // 32 bytes
	if _, err := settings.LoadBox(filepath.Join(t.TempDir(), "never-created.key")); err != nil {
		t.Fatal(err)
	}
	t.Setenv(settings.KeyEnv, "too-short")
	if _, err := settings.LoadBox(""); err == nil {
		t.Error("a short key was accepted")
	}
}

func TestKeyPathFor(t *testing.T) {
	for dsn, want := range map[string]string{
		"/data/costblame.db":         "/data/costblame.key",
		"file:/data/c.db?mode=rwc":   "/data/costblame.key",
		"costblame.db":               "costblame.key",
		":memory:":                   "",
		"file::memory:?cache=shared": "",
	} {
		if got := settings.KeyPathFor(dsn); got != want {
			t.Errorf("KeyPathFor(%q) = %q, want %q", dsn, got, want)
		}
	}
}
