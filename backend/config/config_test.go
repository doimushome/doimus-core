package config

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestSetAIAllowSensitivePreservesUnknownKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	initial := "server:\n  port: 8765\nfuture_key: keep-me\nai:\n  enabled: true\n  layers: 16\n"
	if err := os.WriteFile(path, []byte(initial), 0600); err != nil {
		t.Fatal(err)
	}

	if err := SetAIAllowSensitive(path, true); err != nil {
		t.Fatalf("SetAIAllowSensitive: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var fileCfg map[string]any
	if err := yaml.Unmarshal(raw, &fileCfg); err != nil {
		t.Fatal(err)
	}
	if fileCfg["future_key"] != "keep-me" {
		t.Fatalf("unknown key was dropped: %v", fileCfg)
	}
	aiCfg, ok := fileCfg["ai"].(map[string]any)
	if !ok || aiCfg["allow_sensitive_control"] != true {
		t.Fatalf("ai config = %v, want allow_sensitive_control=true", fileCfg["ai"])
	}
	if aiCfg["enabled"] != true || aiCfg["layers"] != 16 {
		t.Fatalf("existing ai keys were dropped: %v", aiCfg)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("config mode = %o, want 600", info.Mode().Perm())
	}
}

func TestSetAIAllowSensitiveSurvivesConfigLoad(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DOIMUS_DATA", dir)
	path := filepath.Join(dir, "config.yaml")
	initial := "server:\n  port: 8765\n  secret: abc123\n  pin_hash: hashed\nai:\n  allow_sensitive_control: true\n"
	if err := os.WriteFile(path, []byte(initial), 0600); err != nil {
		t.Fatal(err)
	}
	if err := SetAIAllowSensitive(path, true); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.AI.AIAllowSensitive {
		t.Fatal("the persisted toggle must be read back on restart")
	}
	if cfg.Server.PinHash != "hashed" {
		t.Fatalf("pin hash lost: %q", cfg.Server.PinHash)
	}
}

func TestConfigWritersDoNotLoseEachOthersUpdates(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DOIMUS_DATA", dir)
	path := ConfigFilePath()
	initial := "server:\n  port: 8765\n  secret: abc123\n  pin_hash: old-hash\nai:\n  allow_sensitive_control: false\n"
	if err := os.WriteFile(path, []byte(initial), 0600); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 25; i++ {
			if err := SetAIAllowSensitive(path, true); err != nil {
				t.Errorf("toggle: %v", err)
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 25; i++ {
			if err := SetPinHash("new-hash"); err != nil {
				t.Errorf("pin: %v", err)
			}
		}
	}()
	wg.Wait()

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "pin_hash: new-hash") || !strings.Contains(string(raw), "allow_sensitive_control: true") {
		t.Fatalf("a concurrent writer lost an update:\n%s", raw)
	}
}

func TestAIConfigLegacyLayersMigration(t *testing.T) {
	tests := []struct {
		name string
		yaml string
		want bool
	}{
		{name: "legacy zero disables", yaml: "ai:\n  layers: 0\n", want: false},
		{name: "legacy positive enables", yaml: "ai:\n  layers: 16\n", want: true},
		{name: "legacy invalid depth disables", yaml: "ai:\n  layers: 21\n", want: false},
		{name: "explicit enabled overrides legacy", yaml: "ai:\n  enabled: true\n  layers: 0\n", want: true},
		{name: "explicit disabled", yaml: "ai:\n  enabled: false\n", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Config{AI: AIConfig{Enabled: true}}
			if err := yaml.Unmarshal([]byte(tt.yaml), &cfg); err != nil {
				t.Fatal(err)
			}
			if cfg.AI.Enabled != tt.want {
				t.Fatalf("AI.Enabled = %t, want %t", cfg.AI.Enabled, tt.want)
			}
		})
	}
}
