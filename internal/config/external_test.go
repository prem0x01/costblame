package config

import (
	"os"
	"path/filepath"
	"testing"
)

func loadWith(t *testing.T, yaml string, env map[string]string) *Config {
	t.Helper()
	for _, k := range []string{"GITHUB_WEBHOOK_SECRET", "GITHUB_TOKEN", "GITLAB_WEBHOOK_SECRET", "GITLAB_TOKEN",
		"ARGOCD_WEBHOOK_TOKEN", "ANTHROPIC_API_KEY", "OPENAI_API_KEY", "OPENAI_BASE_URL", "OLLAMA_HOST",
		"SLACK_BOT_TOKEN", "SLACK_CHANNEL"} {
		t.Setenv(k, "")
	}
	for k, v := range env {
		t.Setenv(k, v)
	}
	f := filepath.Join(t.TempDir(), "costblame.yaml")
	if err := os.WriteFile(f, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(f)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// Defaults must not count as "set by config", or every section would be locked.
func TestExternal_DefaultsAreNotExternal(t *testing.T) {
	cfg := loadWith(t, "server:\n  port: 9000\n", nil)
	if len(cfg.External) != 0 {
		t.Errorf("nothing was configured, but External = %v", cfg.External)
	}
}

func TestExternal_FileAndEnvLockTheirSection(t *testing.T) {
	cfg := loadWith(t, "cost:\n  aws:\n    region: eu-west-1\nsources:\n  gitlab:\n    base_url: https://gl.example\n",
		map[string]string{"GITHUB_WEBHOOK_SECRET": "s3", "COSTBLAME_NOTIFY_SLACK_CHANNEL": "#ops", "ANTHROPIC_API_KEY": "k"})
	want := map[string]bool{SecAWS: true, SecGitLab: true, SecGitHub: true, SecSlack: true, SecLLM: true}
	for sec := range want {
		if !cfg.External[sec] {
			t.Errorf("section %q should be set by config", sec)
		}
	}
	if cfg.External[SecArgoCD] {
		t.Error("argocd was not configured but is locked")
	}
}
