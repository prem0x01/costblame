package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLoad_CostDefaults(t *testing.T) {
	load := func(yaml string) *Config {
		t.Helper()
		p := filepath.Join(t.TempDir(), "c.yaml")
		if err := os.WriteFile(p, []byte(yaml), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := Load(p)
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	c := load("server:\n  port: 1\n").Cost
	if c.PollInterval != 6*time.Hour {
		t.Errorf("poll interval = %v, want 6h", c.PollInterval)
	}
	if !strings.Contains(strings.Join(c.AWS.ExcludeChargeTypes, ","), "Tax,Support,Credit,Refund") {
		t.Errorf("excluded charges = %v", c.AWS.ExcludeChargeTypes)
	}
	if got := load("cost:\n  aws:\n    exclude_charge_types: []\n").Cost.AWS.ExcludeChargeTypes; len(got) != 0 {
		t.Errorf("an empty list should count everything, got %v", got)
	}
	if got := load("cost:\n  aws:\n    exclude_charge_types: [Tax]\n").Cost.AWS.ExcludeChargeTypes; len(got) != 1 || got[0] != "Tax" {
		t.Errorf("a list replaces the default, got %v", got)
	}
}
