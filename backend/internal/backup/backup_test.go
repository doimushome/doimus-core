package backup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"database/sql"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"golang.org/x/crypto/scrypt"
	"gopkg.in/yaml.v3"
)

// A safe archive must not carry the JWT signing key; restore must inherit the
// live hub's jwt_secret alongside its encryption secret and PIN hash.
func TestMergeConfig_JWTSecretRedactedAndInherited(t *testing.T) {
	raw := []byte("server:\n  port: 8765\n  secret: s-secret\n  jwt_secret: s-jwt\n  pin_hash: h\n  pin: legacy-pin\n")
	safe, err := mergeConfig(raw, nil, redactSecrets)
	if err != nil {
		t.Fatalf("redactSecrets: %v", err)
	}
	if bytes.Contains(safe, []byte("s-jwt")) || bytes.Contains(safe, []byte("s-secret")) || bytes.Contains(safe, []byte("legacy-pin")) {
		t.Fatalf("safe archive leaked a server secret:\n%s", safe)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(safe, &doc); err != nil {
		t.Fatalf("unmarshal safe config: %v", err)
	}
	server := doc["server"].(map[string]any)
	if v, present := server["jwt_secret"]; !present || v != "" {
		t.Errorf("jwt_secret should be present but blank in a safe archive; got %v", v)
	}

	live := map[string]any{
		"server": map[string]any{
			"secret":     "live-secret",
			"jwt_secret": "live-jwt",
			"pin_hash":   "live-hash",
		},
	}
	restored, err := mergeConfig(safe, live, inheritSecrets)
	if err != nil {
		t.Fatalf("inheritSecrets: %v", err)
	}
	var restoredDoc map[string]any
	if err := yaml.Unmarshal(restored, &restoredDoc); err != nil {
		t.Fatalf("unmarshal restored config: %v", err)
	}
	restoredServer := restoredDoc["server"].(map[string]any)
	if restoredServer["jwt_secret"] != "live-jwt" {
		t.Errorf("restored jwt_secret = %v; want live-jwt", restoredServer["jwt_secret"])
	}
	if restoredServer["secret"] != "live-secret" || restoredServer["pin_hash"] != "live-hash" {
		t.Errorf("restored secrets = %v; want live values", restoredServer)
	}
}

func TestWriteRestoreRoundTrip(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "doimus.db")
	cfgPath := filepath.Join(dir, "config.yaml")

	// Live hub state, whose secrets must survive the restore.
	if err := os.WriteFile(cfgPath, []byte("server:\n  port: 8765\n  secret: live-secret\n  pin_hash: live-hash\ntimezone: Europe/Rome\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dbPath, []byte("OLDDB"), 0o600); err != nil {
		t.Fatal(err)
	}

	// An archive built from a different state.
	srcDir := t.TempDir()
	srcCfg := filepath.Join(srcDir, "config.yaml")
	if err := os.WriteFile(srcCfg, []byte("server:\n  port: 8765\n  secret: archive-secret\n  pin_hash: archive-hash\ntimezone: UTC\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	err := Write(&buf, filepath.Join(srcDir, "doimus.db"), srcCfg, "1.2.3", func(dst string) error {
		return os.WriteFile(dst, []byte("NEWDB"), 0o600)
	}, "safe", "", "", "")
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	if bytes.Contains(buf.Bytes(), []byte("archive-secret")) {
		t.Fatal("archive leaked the server secret")
	}

	safety, err := Restore(&buf, dbPath, cfgPath, "", "", "")
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if safety == "" {
		t.Fatal("expected a safety directory")
	}

	if got, _ := os.ReadFile(dbPath); string(got) != "NEWDB" {
		t.Fatalf("database not restored: %q", got)
	}

	gotCfg, _ := os.ReadFile(cfgPath)
	var m map[string]any
	if err := yaml.Unmarshal(gotCfg, &m); err != nil {
		t.Fatal(err)
	}
	server, _ := m["server"].(map[string]any)
	if server["secret"] != "live-secret" {
		t.Fatalf("secret not preserved: %v", server["secret"])
	}
	if server["pin_hash"] != "live-hash" {
		t.Fatalf("pin_hash not preserved: %v", server["pin_hash"])
	}
	if m["timezone"] != "UTC" {
		t.Fatalf("archived config not applied: %v", m["timezone"])
	}

	// The previous database was saved alongside.
	if _, err := os.Stat(filepath.Join(safety, "doimus.db")); err != nil {
		t.Fatalf("safety copy missing: %v", err)
	}
}

func TestRestoreRejectsArchiveWithoutDatabase(t *testing.T) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	_ = writeBytes(tw, ArchiveConfig, []byte("server: {}\n"))
	_ = tw.Close()
	_ = gz.Close()

	dir := t.TempDir()
	if _, err := Restore(&buf, filepath.Join(dir, "doimus.db"), filepath.Join(dir, "config.yaml"), "", "", ""); err == nil {
		t.Fatal("expected an error for an archive without a database")
	}
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

func TestRestoreLargeEntriesUsesBoundedMemory(t *testing.T) {
	const entrySize = 32 << 20
	dir := t.TempDir()
	installDir := filepath.Join(dir, "plugins")
	if err := os.Mkdir(installDir, 0o755); err != nil {
		t.Fatal(err)
	}
	archive, err := os.Create(filepath.Join(dir, "backup.gz"))
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(archive)
	tw := tar.NewWriter(gz)
	for _, name := range []string{ArchiveDataDB, "plugins/example/data.bin"} {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: entrySize}); err != nil {
			t.Fatal(err)
		}
		if _, err := io.CopyN(tw, zeroReader{}, entrySize); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	dbPath := filepath.Join(dir, "doimus.db")
	if _, err := RestoreFromPath(archive.Name(), dbPath, filepath.Join(dir, "config.yaml"), "", installDir, ""); err != nil {
		t.Fatalf("restore large entries: %v", err)
	}
	runtime.ReadMemStats(&after)
	allocated := after.TotalAlloc - before.TotalAlloc
	t.Logf("restore allocated %d bytes for two 32 MiB entries", allocated)
	if allocated > 16<<20 {
		t.Fatalf("restore allocated %d bytes for streamed entries; want at most 16 MiB", allocated)
	}
	for _, name := range []string{dbPath, filepath.Join(installDir, "example", "data.bin")} {
		info, err := os.Stat(name)
		if err != nil {
			t.Fatal(err)
		}
		if info.Size() != entrySize {
			t.Fatalf("%s size = %d, want %d", name, info.Size(), entrySize)
		}
	}
}

func TestRestoreRejectsOversizedEntry(t *testing.T) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(&tar.Header{Name: ArchiveDataDB, Size: maxEntrySize + 1}); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if _, err := restoreFromTar(tar.NewReader(&buf), filepath.Join(dir, "doimus.db"), filepath.Join(dir, "config.yaml"), "", ""); err == nil {
		t.Fatal("expected oversized entry to be rejected")
	}
}

func TestRestoreTruncatedDatabaseKeepsOriginal(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "doimus.db")
	if err := os.WriteFile(dbPath, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(&tar.Header{Name: ArchiveDataDB, Size: 1024}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte("incomplete")); err != nil {
		t.Fatal(err)
	}
	if _, err := restoreFromTar(tar.NewReader(&buf), dbPath, filepath.Join(dir, "config.yaml"), "", ""); err == nil {
		t.Fatal("expected truncated database to be rejected")
	}
	got, err := os.ReadFile(dbPath)
	if err != nil || string(got) != "original" {
		t.Fatalf("original database = %q, err = %v", got, err)
	}
	matches, err := filepath.Glob(filepath.Join(dir, ".restore-db-*"))
	if err != nil || len(matches) != 0 {
		t.Fatalf("temporary database files remain: %v, err = %v", matches, err)
	}
}

func TestRestoreStagesPluginsBeforeTouchingLiveFiles(t *testing.T) {
	dir := t.TempDir()
	installDir := filepath.Join(dir, "plugins")
	livePlugin := filepath.Join(installDir, "live", "keep.js")
	dbPath := filepath.Join(dir, "doimus.db")
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.MkdirAll(filepath.Dir(livePlugin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(livePlugin, []byte("ORIGINAL"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dbPath, []byte("LIVEDB"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte("server: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	_ = writeBytes(tw, "plugins/live/new.js", []byte("NEW"))
	if err := tw.WriteHeader(&tar.Header{Name: ArchiveDataDB, Size: maxEntrySize + 1}); err != nil {
		t.Fatal(err)
	}
	_ = tw.Close()

	if _, err := restoreFromTar(tar.NewReader(&buf), dbPath, cfgPath, installDir, ""); err == nil {
		t.Fatal("expected the malformed archive to be rejected")
	}
	if _, err := os.Stat(filepath.Join(installDir, "live", "new.js")); err == nil {
		t.Fatal("plugin file was written before the archive was fully validated")
	}
	if got, _ := os.ReadFile(livePlugin); string(got) != "ORIGINAL" {
		t.Fatalf("existing plugin file changed: %q", got)
	}
	if got, _ := os.ReadFile(dbPath); string(got) != "LIVEDB" {
		t.Fatalf("database changed: %q", got)
	}
	if matches, _ := filepath.Glob(filepath.Join(dir, ".restore-safety-*")); len(matches) != 0 {
		t.Fatalf("safety copy created for a rejected archive: %v", matches)
	}
}

func TestRestoreRollsBackAppliedPluginsOnFailure(t *testing.T) {
	dir := t.TempDir()
	installDir := filepath.Join(dir, "plugins")
	dbPath := filepath.Join(dir, "doimus.db")
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.MkdirAll(filepath.Join(installDir, "aaa"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(installDir, "aaa", "added.js"), []byte("ORIGINAL"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A directory where an archive plugin file must be written makes the
	// apply step fail after earlier files have been replaced.
	if err := os.MkdirAll(filepath.Join(installDir, "zzz", "collision.js"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dbPath, []byte("LIVEDB"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte("server:\n  port: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	_ = writeBytes(tw, "plugins/aaa/added.js", []byte("UPDATED"))
	_ = writeBytes(tw, "plugins/bbb/new.js", []byte("NEW"))
	_ = writeBytes(tw, "plugins/zzz/collision.js", []byte("BLOCKED"))
	_ = writeBytes(tw, ArchiveDataDB, []byte("NEWDB"))
	_ = writeBytes(tw, ArchiveConfig, []byte("server:\n  port: 2\n"))
	_ = tw.Close()

	if _, err := restoreFromTar(tar.NewReader(&buf), dbPath, cfgPath, installDir, ""); err == nil {
		t.Fatal("expected the colliding plugin file to fail the restore")
	}
	if got, _ := os.ReadFile(filepath.Join(installDir, "aaa", "added.js")); string(got) != "ORIGINAL" {
		t.Fatalf("replaced plugin file was not rolled back: %q", got)
	}
	if _, err := os.Stat(filepath.Join(installDir, "bbb", "new.js")); err == nil {
		t.Fatal("newly written plugin file was not removed on rollback")
	}
	if got, _ := os.ReadFile(dbPath); string(got) != "LIVEDB" {
		t.Fatalf("database changed on failed apply: %q", got)
	}
	if got, _ := os.ReadFile(cfgPath); string(got) != "server:\n  port: 1\n" {
		t.Fatalf("config changed on failed apply: %q", got)
	}
	safety, err := filepath.Glob(filepath.Join(dir, ".restore-safety-*"))
	if err != nil || len(safety) != 1 {
		t.Fatalf("safety directories = %v, err = %v", safety, err)
	}
	if got, err := os.ReadFile(filepath.Join(safety[0], "plugins", "aaa", "added.js")); err != nil || string(got) != "ORIGINAL" {
		t.Fatalf("plugin safety copy = %q, err = %v", got, err)
	}
}

func TestRestoreKeepsPluginFilesWithHubFilenames(t *testing.T) {
	dir := t.TempDir()
	installDir := filepath.Join(dir, "plugins")
	dbPath := filepath.Join(dir, "doimus.db")
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.MkdirAll(installDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dbPath, []byte("LIVEDB"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte("server:\n  port: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	_ = writeBytes(tw, "plugins/pkg/config.yaml", []byte("PLUGIN-CONFIG"))
	_ = writeBytes(tw, "plugins/pkg/doimus.db", []byte("PLUGIN-DB"))
	_ = writeBytes(tw, ArchiveDataDB, []byte("NEWDB"))
	_ = writeBytes(tw, ArchiveConfig, []byte("server:\n  port: 2\n"))
	_ = tw.Close()

	if _, err := restoreFromTar(tar.NewReader(&buf), dbPath, cfgPath, installDir, ""); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	for name, want := range map[string]string{
		filepath.Join(installDir, "pkg", "config.yaml"): "PLUGIN-CONFIG",
		filepath.Join(installDir, "pkg", "doimus.db"):   "PLUGIN-DB",
		dbPath: "NEWDB",
	} {
		got, err := os.ReadFile(name)
		if err != nil || string(got) != want {
			t.Fatalf("%s = %q, err = %v; want %q", name, got, err, want)
		}
	}
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	server, _ := doc["server"].(map[string]any)
	if server["port"] != 2 {
		t.Fatalf("hub config was overwritten by the plugin file: %q", raw)
	}
}

func TestRestoreIgnoresPathTraversalEntries(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "doimus.db")
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("server:\n  secret: s\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	_ = writeBytes(tw, "../evil.txt", []byte("x"))
	_ = writeBytes(tw, ArchiveDataDB, []byte("DB"))
	_ = tw.Close()
	_ = gz.Close()

	if _, err := Restore(&buf, dbPath, cfgPath, "", "", ""); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(dir), "evil.txt")); err == nil {
		t.Fatal("a path-traversal entry was written outside the data dir")
	}
}

func TestRestoreRejectsPluginPathTraversal(t *testing.T) {
	dir := t.TempDir()
	installDir := filepath.Join(dir, "plugins")
	if err := os.MkdirAll(installDir, 0o755); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(dir, "doimus.db")
	cfgPath := filepath.Join(dir, "config.yaml")

	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	_ = writeBytes(tw, "plugins/../../outside.txt", []byte("escape"))
	_ = writeBytes(tw, ArchiveDataDB, []byte("DB"))
	_ = tw.Close()
	_ = gz.Close()

	if _, err := Restore(&buf, dbPath, cfgPath, "", installDir, ""); err == nil {
		t.Fatal("expected plugin path traversal to be rejected")
	}
	if _, err := os.Stat(filepath.Join(dir, "outside.txt")); err == nil {
		t.Fatal("plugin archive entry was written outside the install directory")
	}
}

func TestRestoreReplacesSymlinkedPluginDir(t *testing.T) {
	dir := t.TempDir()
	installDir := filepath.Join(dir, "plugins")
	outsideDir := filepath.Join(dir, "outside")
	if err := os.MkdirAll(filepath.Join(installDir, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(installDir, "pkg", "escape")); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	_ = writeBytes(tw, "plugins/pkg/escape/payload.js", []byte("escape"))
	_ = writeBytes(tw, ArchiveDataDB, []byte("DB"))
	_ = tw.Close()
	_ = gz.Close()

	if _, err := Restore(&buf, filepath.Join(dir, "doimus.db"), filepath.Join(dir, "config.yaml"), "", installDir, ""); err != nil {
		t.Fatalf("restore should replace symlinked plugin dir safely: %v", err)
	}
	if _, err := os.Stat(filepath.Join(outsideDir, "payload.js")); err == nil {
		t.Fatal("plugin archive entry was written through a symlink")
	}
	got, err := os.ReadFile(filepath.Join(installDir, "pkg", "escape", "payload.js"))
	if err != nil || string(got) != "escape" {
		t.Fatalf("expected plugin file extracted inside install dir, got %q err %v", got, err)
	}
}

func TestMigrationRoundTripAdoptsEncryptionSecretKeepsSession(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "doimus.db")
	cfgPath := filepath.Join(dir, "config.yaml")

	// Live hub state (the hub receiving the restore) with its own secrets.
	if err := os.WriteFile(cfgPath, []byte("server:\n  port: 8765\n  secret: new-secret\n  jwt_secret: new-jwt\n  pin_hash: new-hash\ntimezone: Europe/Rome\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dbPath, []byte("OLDDB"), 0o600); err != nil {
		t.Fatal(err)
	}

	srcDir := t.TempDir()
	srcCfg := filepath.Join(srcDir, "config.yaml")
	if err := os.WriteFile(srcCfg, []byte("server:\n  port: 8765\n  secret: old-secret\n  jwt_secret: old-jwt\n  pin_hash: old-hash\ntimezone: UTC\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	err := Write(&buf, filepath.Join(srcDir, "doimus.db"), srcCfg, "1.2.3", func(dst string) error {
		return os.WriteFile(dst, []byte("NEWDB"), 0o600)
	}, "migration", "passphrase123", "", "")
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	if !isEncrypted(buf.Bytes()) {
		t.Fatal("expected encrypted archive")
	}
	if bytes.Contains(buf.Bytes(), []byte("old-secret")) {
		t.Fatal("passphrase encryption failed to hide secret")
	}

	safety, err := Restore(&buf, dbPath, cfgPath, "passphrase123", "", "")
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if safety == "" {
		t.Fatal("expected safety dir")
	}
	if got, _ := os.ReadFile(dbPath); string(got) != "NEWDB" {
		t.Fatalf("database not restored: %q", got)
	}

	gotCfg, _ := os.ReadFile(cfgPath)
	var m map[string]any
	if err := yaml.Unmarshal(gotCfg, &m); err != nil {
		t.Fatal(err)
	}
	server, _ := m["server"].(map[string]any)
	// The encryption secret must come from the archive so the restored
	// database's encrypted columns stay decryptable.
	if server["secret"] != "old-secret" {
		t.Fatalf("secret not adopted: %v", server["secret"])
	}
	// The restoring hub's own session credentials must survive: replacing
	// the signing key logs out the phone that issued the restore, and replacing
	// the PIN hash leaves pairing-pin.txt on disk mismatched.
	if server["jwt_secret"] != "new-jwt" {
		t.Fatalf("live jwt_secret not kept: %v", server["jwt_secret"])
	}
	if server["pin_hash"] != "new-hash" {
		t.Fatalf("live pin_hash not kept: %v", server["pin_hash"])
	}
	if m["timezone"] != "UTC" {
		t.Fatalf("archived config not applied: %v", m["timezone"])
	}
}

func writePushHubDB(t *testing.T, path string) {
	t.Helper()
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatalf("open test hub db: %v", err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE hub_config (key TEXT PRIMARY KEY, value TEXT NOT NULL)`); err != nil {
		t.Fatalf("create hub_config: %v", err)
	}
	rows := map[string]string{
		"push_relay_enabled":         "true",
		"push_relay_hub_id":          "hub-original",
		"push_relay_private_key":     "private-key",
		"push_relay_recovery_secret": "recovery-secret",
		"push_relay_prefs":           `{"away_only":true}`,
		"push_relay_rules":           `[]`,
	}
	for key, value := range rows {
		if _, err := db.Exec(`INSERT INTO hub_config (key, value) VALUES (?, ?)`, key, value); err != nil {
			t.Fatalf("insert hub_config %s: %v", key, err)
		}
	}
}

func hubConfigValue(t *testing.T, path, key string) (string, bool) {
	t.Helper()
	db, err := sql.Open("sqlite3", path+"?mode=ro")
	if err != nil {
		t.Fatalf("open restored hub db: %v", err)
	}
	defer db.Close()
	var value string
	err = db.QueryRow(`SELECT value FROM hub_config WHERE key = ?`, key).Scan(&value)
	if err == sql.ErrNoRows {
		return "", false
	}
	if err != nil {
		t.Fatalf("query hub_config %s: %v", key, err)
	}
	return value, true
}

func assertPushRelayIdentityCleared(t *testing.T, dbPath string) {
	t.Helper()
	for _, key := range []string{"push_relay_enabled", "push_relay_hub_id", "push_relay_private_key"} {
		if _, ok := hubConfigValue(t, dbPath, key); ok {
			t.Errorf("restored database still carries %s", key)
		}
	}
	for _, key := range []string{"push_relay_recovery_secret", "push_relay_prefs", "push_relay_rules"} {
		if _, ok := hubConfigValue(t, dbPath, key); !ok {
			t.Errorf("restored database lost %s; want recovery/prefs/rules preserved", key)
		}
	}
}

func TestMigrationArchiveStripsPushRelayIdentity(t *testing.T) {
	srcDir := t.TempDir()
	srcDB := filepath.Join(srcDir, "doimus.db")
	writePushHubDB(t, srcDB)
	srcCfg := filepath.Join(srcDir, "config.yaml")
	if err := os.WriteFile(srcCfg, []byte("server:\n  port: 8765\n  secret: old-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	err := Write(&buf, srcDB, srcCfg, "1.2.3", func(dst string) error {
		raw, err := os.ReadFile(srcDB)
		if err != nil {
			return err
		}
		return os.WriteFile(dst, raw, 0o600)
	}, "migration", "passphrase123", "", "")
	if err != nil {
		t.Fatalf("Write: %v", err)
	}

	dir := t.TempDir()
	dbPath := filepath.Join(dir, "doimus.db")
	if _, err := Restore(&buf, dbPath, filepath.Join(dir, "config.yaml"), "passphrase123", "", ""); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	assertPushRelayIdentityCleared(t, dbPath)
}

func TestRestoreScrubsLegacyMigrationPushRelayIdentity(t *testing.T) {
	srcDir := t.TempDir()
	srcDB := filepath.Join(srcDir, "doimus.db")
	writePushHubDB(t, srcDB)
	dbBytes, err := os.ReadFile(srcDB)
	if err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	_ = writeBytes(tw, ArchiveConfig, []byte("server:\n  port: 8765\n  secret: old-secret\n"))
	_ = writeBytes(tw, ArchiveDataDB, dbBytes)
	_ = tw.Close()
	_ = gz.Close()

	dir := t.TempDir()
	dbPath := filepath.Join(dir, "doimus.db")
	if _, err := Restore(&buf, dbPath, filepath.Join(dir, "config.yaml"), "", "", ""); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	assertPushRelayIdentityCleared(t, dbPath)
}

func TestRestoreLegacyEncryptedArchive(t *testing.T) {
	dir := t.TempDir()
	srcCfg := filepath.Join(dir, "source-config.yaml")
	if err := os.WriteFile(srcCfg, []byte("server:\n  secret: old-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var plain bytes.Buffer
	if err := Write(&plain, filepath.Join(dir, "source.db"), srcCfg, "1.0.0", func(dst string) error {
		return os.WriteFile(dst, []byte("DB"), 0o600)
	}, "safe", "", "", ""); err != nil {
		t.Fatal(err)
	}
	legacy, err := encryptLegacyArchive(plain.Bytes(), "passphrase")
	if err != nil {
		t.Fatal(err)
	}

	dbPath := filepath.Join(dir, "restored.db")
	if _, err := Restore(bytes.NewReader(legacy), dbPath, filepath.Join(dir, "restored-config.yaml"), "passphrase", "", ""); err != nil {
		t.Fatalf("restore legacy encrypted archive: %v", err)
	}
	if got, err := os.ReadFile(dbPath); err != nil || string(got) != "DB" {
		t.Fatalf("restored database = %q, err = %v", got, err)
	}
}

// encryptLegacyArchive mints a v1-format archive for the legacy-decrypt test.
// The production writer only emits v2; this stays in the test so the compat
// path is covered without a dead minting function in the package.
func encryptLegacyArchive(plain []byte, passphrase string) ([]byte, error) {
	salt := make([]byte, saltLen)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	key, err := scrypt.Key([]byte(passphrase), salt, scryptN, scryptR, scryptP, scryptKeyLen)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, nonceLen)
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	ct := gcm.Seal(nil, nonce, plain, nil)

	out := make([]byte, 0, len(encMagic)+saltLen+nonceLen+len(ct))
	out = append(out, []byte(encMagic)...)
	out = append(out, salt...)
	out = append(out, nonce...)
	out = append(out, ct...)
	return out, nil
}

func TestEncryptedArchiveRejectsTampering(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("server:\n  secret: secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := Write(&buf, filepath.Join(dir, "source.db"), cfgPath, "1.0.0", func(dst string) error {
		return os.WriteFile(dst, []byte("DB"), 0o600)
	}, "safe", "passphrase", "", ""); err != nil {
		t.Fatal(err)
	}
	tampered := append([]byte(nil), buf.Bytes()...)
	tampered[len(tampered)-1] ^= 0xff

	dbPath := filepath.Join(dir, "restored.db")
	if _, err := Restore(bytes.NewReader(tampered), dbPath, filepath.Join(dir, "restored-config.yaml"), "passphrase", "", ""); err == nil {
		t.Fatal("expected tampered encrypted archive to be rejected")
	}
	if _, err := os.Stat(dbPath); err == nil {
		t.Fatal("tampered archive was applied")
	}
}

func TestRestoreEncryptedRequiresPassphrase(t *testing.T) {
	dir := t.TempDir()
	srcDir := t.TempDir()
	srcCfg := filepath.Join(srcDir, "config.yaml")
	if err := os.WriteFile(srcCfg, []byte("server:\n  secret: s\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	err := Write(&buf, filepath.Join(srcDir, "doimus.db"), srcCfg, "1.0.0", func(dst string) error {
		return os.WriteFile(dst, []byte("DB"), 0o600)
	}, "migration", "pw", "", "")
	if err != nil {
		t.Fatal(err)
	}
	archive := append([]byte(nil), buf.Bytes()...)
	dbPath := filepath.Join(dir, "doimus.db")
	if _, err := Restore(bytes.NewReader(archive), dbPath, filepath.Join(dir, "config.yaml"), "", "", ""); !errors.Is(err, ErrPassphrase) {
		t.Fatalf("missing passphrase: err = %v; want ErrPassphrase", err)
	}
	if _, err := Restore(bytes.NewReader(archive), dbPath, filepath.Join(dir, "config.yaml"), "wrong", "", ""); !errors.Is(err, ErrPassphrase) {
		t.Fatalf("wrong passphrase: err = %v; want ErrPassphrase", err)
	}
}

// readArchiveEntries reads a gzip tar archive into name→content for assertions.
func readArchiveEntries(t *testing.T, data []byte) map[string]string {
	t.Helper()
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("gzip: %v", err)
	}
	defer gz.Close()
	out := map[string]string{}
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("tar: %v", err)
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		content, err := io.ReadAll(tr)
		if err != nil {
			t.Fatalf("read entry %s: %v", hdr.Name, err)
		}
		out[hdr.Name] = string(content)
	}
	return out
}

// Migration archives carry plugin state; safe archives must not.
func TestPluginDataOnlyInMigrationArchive(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "doimus.db")
	cfgPath := filepath.Join(dir, "config.yaml")
	installDir := filepath.Join(dir, "plugins")
	pluginDataDir := filepath.Join(dir, "plugin-data")
	if err := os.WriteFile(dbPath, []byte("DB"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte("server:\n  port: 8765\n  secret: s\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(installDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sessionDir := filepath.Join(pluginDataDir, "doimus-x")
	if err := os.MkdirAll(sessionDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sessionDir, "session.json"), []byte(`{"token":"secret"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	snapshot := func(dst string) error { return os.WriteFile(dst, []byte("DB"), 0o600) }

	var safe bytes.Buffer
	if err := Write(&safe, dbPath, cfgPath, "1", snapshot, "safe", "", installDir, pluginDataDir); err != nil {
		t.Fatalf("safe Write: %v", err)
	}
	for name := range readArchiveEntries(t, safe.Bytes()) {
		if strings.HasPrefix(name, ArchivePluginDataRoot) {
			t.Fatalf("safe archive contains plugin data entry %q", name)
		}
	}

	var migration bytes.Buffer
	if err := Write(&migration, dbPath, cfgPath, "1", snapshot, "migration", "", installDir, pluginDataDir); err != nil {
		t.Fatalf("migration Write: %v", err)
	}
	entries := readArchiveEntries(t, migration.Bytes())
	const wantName = ArchivePluginDataRoot + "doimus-x/session.json"
	if got := entries[wantName]; got != `{"token":"secret"}` {
		t.Fatalf("migration archive entry %q = %q; want session content", wantName, got)
	}

	// Restore into a fresh hub and confirm plugin data lands.
	targetDir := t.TempDir()
	targetData := filepath.Join(targetDir, "plugin-data")
	if _, err := Restore(bytes.NewReader(migration.Bytes()),
		filepath.Join(targetDir, "doimus.db"), filepath.Join(targetDir, "config.yaml"),
		"", filepath.Join(targetDir, "plugins"), targetData); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(targetData, "doimus-x", "session.json"))
	if err != nil {
		t.Fatalf("restored plugin data missing: %v", err)
	}
	if string(got) != `{"token":"secret"}` {
		t.Fatalf("restored plugin data = %q", got)
	}
	// Restored files must be group-accessible to the plugin uid.
	fi, err := os.Stat(filepath.Join(targetData, "doimus-x", "session.json"))
	if err != nil {
		t.Fatalf("stat restored file: %v", err)
	}
	if fi.Mode().Perm()&0o660 != 0o660 {
		t.Errorf("restored file mode = %o; want group read/write", fi.Mode().Perm())
	}
	di, err := os.Stat(filepath.Join(targetData, "doimus-x"))
	if err != nil {
		t.Fatalf("stat restored dir: %v", err)
	}
	if di.Mode().Perm()&0o770 != 0o770 || di.Mode()&os.ModeSetgid == 0 {
		t.Errorf("restored dir mode = %v; want setgid group rwx", di.Mode())
	}
}

// A local (dev) install builds each plugin directory with every top-level
// entry except the manifests symlinked to the host repo. The archive must
// follow symlinked directories and include the files beneath them, not write
// an empty directory entry and drop the subtree.
func TestWriteFollowsSymlinkedPluginDirs(t *testing.T) {
	repoDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repoDir, "src", "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "src", "index.js"), []byte("entry\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "src", "nested", "helper.js"), []byte("helper\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A self-referential symlink inside the linked directory must not loop.
	if err := os.Symlink(filepath.Join(repoDir, "src"), filepath.Join(repoDir, "src", "loop")); err != nil {
		t.Fatal(err)
	}

	installDir := filepath.Join(t.TempDir(), "plugins")
	pkgDir := filepath.Join(installDir, "doimus-example")
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "package.json"), []byte(`{"main":"src/index.js"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(repoDir, "src"), filepath.Join(pkgDir, "src")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(repoDir, "src", "index.js"), filepath.Join(pkgDir, "top.js")); err != nil {
		t.Fatal(err)
	}

	srcDir := t.TempDir()
	cfg := filepath.Join(srcDir, "config.yaml")
	if err := os.WriteFile(cfg, []byte("server: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	if err := Write(&buf, filepath.Join(srcDir, "doimus.db"), cfg, "1.0.0",
		func(dst string) error { return os.WriteFile(dst, []byte("DB"), 0o600) },
		"safe", "", installDir, ""); err != nil {
		t.Fatalf("Write: %v", err)
	}

	found := map[string]bool{}
	gz, err := gzip.NewReader(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if hdr.Typeflag == tar.TypeReg {
			found[hdr.Name] = true
		}
	}
	for _, name := range []string{
		"plugins/doimus-example/package.json",
		"plugins/doimus-example/top.js",
		"plugins/doimus-example/src/index.js",
		"plugins/doimus-example/src/nested/helper.js",
	} {
		if !found[name] {
			t.Errorf("archive missing %s", name)
		}
	}
}
