package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/doimus/backend/config"
	"github.com/doimus/backend/internal/backup"
	"github.com/doimus/backend/internal/plugin"
	"github.com/doimus/backend/internal/registry"
)

// pluginBackupBuilder returns the hub archive builder used by
// api.requestBackup. The archive is written outside plugin-data and then moved
// into the requesting plugin's own data directory so a migration archive cannot
// include itself.
func pluginBackupBuilder(cfg *config.Config, store *registry.Store, version string) plugin.BackupBuilder {
	return func(req plugin.BackupRequest, destDir string) (plugin.BackupResult, error) {
		mode := strings.TrimSpace(req.Mode)
		if mode == "" {
			mode = "safe"
		}
		if mode != "safe" && mode != "migration" {
			return plugin.BackupResult{}, fmt.Errorf("backup mode must be 'safe' or 'migration'")
		}
		if mode == "migration" && req.Passphrase == "" {
			return plugin.BackupResult{}, fmt.Errorf("migration backup requires a passphrase")
		}

		now := time.Now().UTC()
		stamp := now.Format("20060102-150405")
		name := fmt.Sprintf("doimus-backup-%s.doimus", stamp)
		if mode == "migration" {
			name = fmt.Sprintf("doimus-backup-%s-migration.doimus", stamp)
		}

		tmp, err := os.CreateTemp(config.DataDirectory(), ".plugin-backup-*")
		if err != nil {
			return plugin.BackupResult{}, fmt.Errorf("create backup temp file: %w", err)
		}
		tmpPath := tmp.Name()
		cleanup := true
		defer func() {
			if cleanup {
				_ = tmp.Close()
				_ = os.Remove(tmpPath)
			}
		}()

		pluginDataRoot := filepath.Join(config.DataDirectory(), "plugin-data")
		if err := backup.Write(tmp, cfg.Storage.Path, config.ConfigFilePath(), version, store.Backup, mode, req.Passphrase, cfg.Plugins.InstallDir, pluginDataRoot); err != nil {
			return plugin.BackupResult{}, fmt.Errorf("build backup: %w", err)
		}
		if err := tmp.Close(); err != nil {
			return plugin.BackupResult{}, fmt.Errorf("close backup archive: %w", err)
		}

		final := filepath.Join(destDir, name)
		if err := os.Rename(tmpPath, final); err != nil {
			return plugin.BackupResult{}, fmt.Errorf("move backup archive: %w", err)
		}
		cleanup = false
		if err := os.Chmod(final, 0o660); err != nil {
			_ = os.Remove(final)
			return plugin.BackupResult{}, fmt.Errorf("set backup permissions: %w", err)
		}
		info, err := os.Stat(final)
		if err != nil {
			return plugin.BackupResult{}, fmt.Errorf("stat backup archive: %w", err)
		}
		return plugin.BackupResult{
			Path:      final,
			Filename:  name,
			Size:      info.Size(),
			CreatedAt: now,
			Mode:      mode,
		}, nil
	}
}
