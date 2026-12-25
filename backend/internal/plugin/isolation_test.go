package plugin

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// Each plugin gets its own state directory under <data>/plugin-data/<package>,
// separate from the hub's data dir root where config.yaml, doimus.db and the
// pairing PIN live.
func TestPreparePluginDataDir_IsolatesPerPlugin(t *testing.T) {
	dataDir := t.TempDir()
	dir, err := preparePluginDataDir(dataDir, "doimus-test")
	if err != nil {
		t.Fatalf("preparePluginDataDir: %v", err)
	}
	want := filepath.Join(dataDir, "plugin-data", "doimus-test")
	if dir != want {
		t.Fatalf("dir = %q; want %q", dir, want)
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("stat plugin data dir: %v", err)
	}
	if !info.IsDir() {
		t.Fatalf("%q is not a directory", dir)
	}
}

// State files written by older versions into the data dir root are copied into
// the plugin's new directory on first run.
func TestPreparePluginDataDir_MigratesLegacyFiles(t *testing.T) {
	dataDir := t.TempDir()
	legacy := filepath.Join(dataDir, "doimus-tuya-sharing.json")
	if err := os.WriteFile(legacy, []byte(`{"token":"legacy"}`), 0o600); err != nil {
		t.Fatalf("write legacy file: %v", err)
	}
	dir, err := preparePluginDataDir(dataDir, "doimus-tuya")
	if err != nil {
		t.Fatalf("preparePluginDataDir: %v", err)
	}
	migrated := filepath.Join(dir, "doimus-tuya-sharing.json")
	got, err := os.ReadFile(migrated)
	if err != nil {
		t.Fatalf("migrated file missing: %v", err)
	}
	if string(got) != `{"token":"legacy"}` {
		t.Fatalf("migrated content = %q", got)
	}
	info, err := os.Stat(migrated)
	if err != nil {
		t.Fatalf("stat migrated file: %v", err)
	}
	if info.Mode().Perm()&0o660 != 0o660 {
		t.Fatalf("migrated file mode = %o; want owner/group read+write so the plugin user can use it", info.Mode().Perm())
	}

	// Another plugin's directory must not receive it.
	other, err := preparePluginDataDir(dataDir, "doimus-other")
	if err != nil {
		t.Fatalf("preparePluginDataDir other: %v", err)
	}
	if _, err := os.Stat(filepath.Join(other, "doimus-tuya-sharing.json")); !os.IsNotExist(err) {
		t.Fatalf("legacy file leaked into another plugin's directory (stat err = %v)", err)
	}
}

// Files created before uid isolation (or brought back by an older restore) are
// owned by the hub uid with mode 0600. The plugin runs under its own uid and
// can only reach them through the shared hub gid, so preparePluginDataDir must
// make them group-readable — otherwise the plugin silently starts without its
// saved session and never opens its transport.
func TestPreparePluginDataDir_NormalizesPreIsolationPermissions(t *testing.T) {
	setPluginCredential(&syscall.Credential{Uid: 1001, Gid: 999, Groups: []uint32{1000}})
	t.Cleanup(func() { setPluginCredential(nil) })

	dataDir := t.TempDir()
	dir, err := preparePluginDataDir(dataDir, "doimus-tuya")
	if err != nil {
		t.Fatalf("preparePluginDataDir: %v", err)
	}
	state := filepath.Join(dir, "doimus-tuya-sharing.json")
	if err := os.WriteFile(state, []byte(`{"token":"legacy"}`), 0o600); err != nil {
		t.Fatalf("write pre-isolation state: %v", err)
	}
	if err := os.Chmod(state, 0o600); err != nil {
		t.Fatalf("chmod state: %v", err)
	}
	nested := filepath.Join(dir, "sub", "cache.json")
	if err := os.MkdirAll(filepath.Dir(nested), 0o700); err != nil {
		t.Fatalf("mkdir nested: %v", err)
	}
	if err := os.WriteFile(nested, []byte(`{}`), 0o600); err != nil {
		t.Fatalf("write nested state: %v", err)
	}

	if _, err := preparePluginDataDir(dataDir, "doimus-tuya"); err != nil {
		t.Fatalf("preparePluginDataDir second run: %v", err)
	}
	for _, path := range []string{state, nested} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat %s: %v", path, err)
		}
		if info.Mode().Perm()&0o660 != 0o660 {
			t.Fatalf("%s mode = %o; want group read+write so the plugin user can use it", path, info.Mode().Perm())
		}
	}
	info, err := os.Stat(filepath.Dir(nested))
	if err != nil {
		t.Fatalf("stat nested dir: %v", err)
	}
	if info.Mode().Perm()&0o770 != 0o770 || info.Mode()&os.ModeSetgid == 0 {
		t.Fatalf("nested dir mode = %o; want 0770 with setgid", info.Mode().Perm())
	}
}

// The plugin child must not inherit the hub's environment; it receives a
// minimal env pointing HOME and DOIMUS_DATA at its own directory.
func TestSandboxEnv_DoesNotInheritHubEnv(t *testing.T) {
	t.Setenv("DOIMUS_SECRET_TEST_VALUE", "top-secret")
	t.Setenv("DOIMUS_LOG_LEVEL", "debug")
	env := sandboxEnv("/data/plugin-data/doimus-x")
	joined := strings.Join(env, "\n")
	if strings.Contains(joined, "DOIMUS_SECRET_TEST_VALUE") || strings.Contains(joined, "DOIMUS_LOG_LEVEL") {
		t.Fatalf("sandbox env leaked hub variables:\n%s", joined)
	}
	if !strings.Contains(joined, "DOIMUS_DATA=/data/plugin-data/doimus-x") {
		t.Fatalf("sandbox env missing plugin DOIMUS_DATA:\n%s", joined)
	}
	if !strings.Contains(joined, "HOME=/data/plugin-data/doimus-x") {
		t.Fatalf("sandbox env missing plugin HOME:\n%s", joined)
	}
	if !strings.Contains(joined, "PATH=") {
		t.Fatalf("sandbox env missing PATH:\n%s", joined)
	}
}
