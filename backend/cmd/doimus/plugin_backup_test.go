package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/doimus/backend/config"
	"github.com/doimus/backend/internal/plugin"
	"github.com/doimus/backend/internal/registry"
)

func TestPluginBackupBuilderSafeAndMigration(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DOIMUS_DATA", dir)

	cfg := &config.Config{
		Storage: config.StorageConfig{Path: filepath.Join(dir, "doimus.db")},
		Plugins: config.PluginsConfig{InstallDir: filepath.Join(dir, "plugins")},
	}
	if err := os.MkdirAll(cfg.Plugins.InstallDir, 0o755); err != nil {
		t.Fatalf("mkdir plugins: %v", err)
	}
	store, err := registry.NewStore(cfg.Storage.Path, "secret")
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer store.Close()

	destDir := filepath.Join(dir, "plugin-data", "doimus-backup")
	if err := os.MkdirAll(destDir, 0o770); err != nil {
		t.Fatalf("mkdir dest: %v", err)
	}
	builder := pluginBackupBuilder(cfg, store, "1.0.0")

	safe, err := builder(plugin.BackupRequest{Mode: "safe"}, destDir)
	if err != nil {
		t.Fatalf("safe backup: %v", err)
	}
	if !strings.HasPrefix(safe.Filename, "doimus-backup-") || safe.Mode != "safe" {
		t.Fatalf("unexpected safe result: %+v", safe)
	}
	if filepath.Dir(safe.Path) != destDir {
		t.Fatalf("archive written to %q; want inside %q", safe.Path, destDir)
	}
	raw, err := os.ReadFile(safe.Path)
	if err != nil {
		t.Fatalf("read safe archive: %v", err)
	}
	if len(raw) == 0 || safe.Size != int64(len(raw)) {
		t.Fatalf("size mismatch: result=%d file=%d", safe.Size, len(raw))
	}
	if bytes.HasPrefix(raw, []byte("doimus-backup-enc-")) {
		t.Fatal("safe backup without passphrase must not be encrypted")
	}

	if _, err := builder(plugin.BackupRequest{Mode: "migration"}, destDir); err == nil || !strings.Contains(err.Error(), "passphrase") {
		t.Fatalf("migration without passphrase err = %v; want passphrase error", err)
	}

	migrated, err := builder(plugin.BackupRequest{Mode: "migration", Passphrase: "pw"}, destDir)
	if err != nil {
		t.Fatalf("migration backup: %v", err)
	}
	if !strings.Contains(migrated.Filename, "-migration") || migrated.Mode != "migration" {
		t.Fatalf("unexpected migration result: %+v", migrated)
	}
	migratedRaw, err := os.ReadFile(migrated.Path)
	if err != nil {
		t.Fatalf("read migration archive: %v", err)
	}
	if !bytes.HasPrefix(migratedRaw, []byte("doimus-backup-enc-v2")) {
		t.Fatalf("migration archive not encrypted: prefix=%q", migratedRaw[:min(len(migratedRaw), 32)])
	}
}
