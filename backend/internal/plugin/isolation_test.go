package plugin

import (
	"os"
	"path/filepath"
	"strings"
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

// The plugin child must not inherit the hub's environment; it receives a
// minimal env pointing HOME and DOIMUS_DATA at its own directory.
func TestSandboxEnv_DoesNotInheritHubEnv(t *testing.T) {
	t.Setenv("DOIMUS_SECRET_TEST_VALUE", "top-secret")
	t.Setenv("DOIMUS_LOG_LEVEL", "debug")
	env := sandboxEnv("/data/plugin-data/doimus-x", "/usr/bin/node")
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
	if !strings.Contains(joined, "PATH=/usr/bin:") {
		t.Fatalf("sandbox env should put the node dir first on PATH:\n%s", joined)
	}
}
