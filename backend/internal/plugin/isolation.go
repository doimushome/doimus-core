package plugin

import (
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
)

// pluginDataSubdir is the directory under the hub data dir where every plugin
// gets its own writable state directory (credentials cache, sessions, etc.).
// Keeping it separate from the data dir root means a plugin cannot read the
// hub's config.yaml, database or pairing PIN even when both share a filesystem.
const pluginDataSubdir = "plugin-data"

// pluginCredential is the credential plugin child processes run under,
// resolved once by ConfigurePluginIsolation (nil = no uid separation).
var pluginCredential atomic.Pointer[syscall.Credential]

func currentPluginCredential() *syscall.Credential {
	return pluginCredential.Load()
}

func setPluginCredential(cred *syscall.Credential) {
	pluginCredential.Store(cred)
}

// ConfigurePluginIsolation resolves the dedicated unprivileged user plugin
// processes should run as and prepares the plugin data root. The outcome is
// logged here and surfaced on each plugin as a warning when reduced.
func ConfigurePluginIsolation(dataDir string, log *slog.Logger) {
	cred, warning := resolvePluginIdentity()
	setPluginCredential(cred)
	if log != nil {
		if cred != nil {
			log.Info("plugin filesystem isolation enabled",
				"plugin_uid", cred.Uid,
				"plugin_gid", cred.Gid,
				"plugin_data_dir", filepath.Join(dataDir, pluginDataSubdir),
			)
		} else if warning != "" {
			log.Warn("plugin filesystem isolation unavailable", "reason", warning)
		}
	}
	if dataDir != "" {
		if err := ensurePluginDataRoot(dataDir); err != nil && log != nil {
			log.Warn("failed to prepare plugin data root", "error", err)
		}
	}
}

func ensurePluginDataRoot(dataDir string) error {
	root := filepath.Join(dataDir, pluginDataSubdir)
	if err := os.MkdirAll(root, 0711); err != nil {
		return err
	}
	return os.Chmod(root, 0711)
}

// pluginDataDir returns the writable state directory for one plugin, or "" when
// no data dir is configured (tests that do not exercise plugin files).
func pluginDataDir(dataDir, packageName string) string {
	if dataDir == "" || packageName == "" {
		return ""
	}
	return filepath.Join(dataDir, pluginDataSubdir, packageName)
}

// preparePluginDataDir creates a plugin's writable state directory and makes it
// group-writable (with setgid) so the plugin user — which keeps the hub's gid
// as a supplementary group — can write there while the hub can still read what
// it writes. On first run it best-effort copies legacy state files that older
// versions wrote into the hub data dir root.
func preparePluginDataDir(dataDir, packageName string) (string, error) {
	dir := pluginDataDir(dataDir, packageName)
	if dir == "" {
		return "", nil
	}
	if err := ensurePluginDataRoot(dataDir); err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0770); err != nil {
		return "", err
	}
	if currentPluginCredential() != nil {
		if err := os.Chmod(dir, 0o770|os.ModeSetgid); err != nil {
			return dir, err
		}
	} else if err := os.Chmod(dir, 0o700); err != nil {
		return dir, err
	}
	migrateLegacyPluginData(dataDir, dir, packageName)
	if currentPluginCredential() != nil {
		normalizePluginDataPermissions(dir)
	}
	return dir, nil
}

// normalizePluginDataPermissions makes state created before uid isolation (or
// restored from an older hub) reachable by the plugin user. Files written by
// the old hub process are owned by the hub uid with mode 0600; the plugin runs
// under its own uid and only reaches this directory through the shared hub gid,
// so those files stay unreadable and the plugin silently starts without its
// saved session (e.g. "no credential is saved yet"). Enforce the same group
// permissions copyFileInto and makeRestoredPluginDataAccessible grant: dirs
// 0770 with setgid, files keep their owner bits plus group read/write.
// Best-effort — entries owned by the plugin uid cannot be chmod'd by the hub
// and already have permissions the plugin can use.
func normalizePluginDataPermissions(dir string) {
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || path == dir {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		if info.IsDir() {
			_ = os.Chmod(path, 0o770|os.ModeSetgid)
			return nil
		}
		if info.Mode().IsRegular() {
			want := (info.Mode().Perm() & 0o700) | 0o660
			if info.Mode().Perm() != want {
				_ = os.Chmod(path, want)
			}
		}
		return nil
	})
}

// legacyDataAliases maps plugins whose legacy on-disk file or directory names
// do not share the package prefix.
var legacyDataAliases = map[string][]string{
	"doimus-presence-simulation": {"presence-simulation-history.json"},
	"doimus-ev-car":              {"ev-models.json"},
	"doimus-ariston-heater":      {"doimus-ariston-session.json", "data"},
}

// migrateLegacyPluginData copies state that older hub versions wrote directly
// into the data dir root (plugins previously inherited DOIMUS_DATA from the
// hub) into the plugin's own directory. Best effort and copy-only: a failure
// leaves the legacy file in place and the plugin re-authenticates normally.
func migrateLegacyPluginData(dataDir, destDir, packageName string) {
	copyEntry := func(name string) {
		src := filepath.Join(dataDir, name)
		info, err := os.Lstat(src)
		if err != nil {
			return
		}
		dst := filepath.Join(destDir, name)
		if _, err := os.Lstat(dst); err == nil {
			return
		}
		if info.IsDir() {
			_ = copyDirTree(src, dst)
			return
		}
		_ = copyFileInto(src, dst, info.Mode().Perm())
	}

	entries, err := os.ReadDir(dataDir)
	if err == nil {
		prefixDot := packageName + "."
		prefixDash := packageName + "-"
		for _, e := range entries {
			name := e.Name()
			if strings.HasPrefix(name, prefixDot) || strings.HasPrefix(name, prefixDash) {
				copyEntry(name)
			}
		}
	}
	for _, name := range legacyDataAliases[packageName] {
		copyEntry(name)
	}
}

func copyFileInto(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil {
		_ = os.Remove(dst)
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}
	// The copied file was created by the hub, so it is owned by the hub's uid;
	// the plugin reaches it through the shared group (the plugin dir is setgid
	// on the hub's gid and the plugin keeps that gid as a supplementary group).
	// Keep owner bits from the source and grant group read/write.
	return os.Chmod(dst, (mode&0o700)|0o660)
}

func copyDirTree(src, dst string) error {
	return filepath.Walk(src, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			if err := os.MkdirAll(target, 0o770); err != nil {
				return err
			}
			return os.Chmod(target, 0o770|os.ModeSetgid)
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		return copyFileInto(path, target, info.Mode().Perm())
	})
}

// sandboxEnv builds the minimal environment a plugin process receives. The
// plugin must not inherit the hub's environment (which carries data-dir paths,
// secrets and runtime tuning), so only PATH, a home and a data dir are passed.
func sandboxEnv(dataDir string) []string {
	path := os.Getenv("PATH")
	if path == "" {
		path = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	}
	env := []string{
		"PATH=" + path,
		"NODE_ENV=production",
		"LANG=C.UTF-8",
	}
	if dataDir != "" {
		env = append(env, "HOME="+dataDir, "DOIMUS_DATA="+dataDir)
	}
	if tz := os.Getenv("TZ"); tz != "" {
		env = append(env, "TZ="+tz)
	}
	return env
}
