package registry

import (
	"database/sql"
	"path/filepath"
	"testing"

	_ "github.com/mattn/go-sqlite3"
)

func TestOAuthTokensAreKeyedByProvider(t *testing.T) {
	store, err := NewStore(":memory:", "secret")
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer store.Close()

	if err := store.SaveOAuthTokens("p1", "google", "g-access", "g-refresh", "Bearer", nil); err != nil {
		t.Fatalf("save google: %v", err)
	}
	if err := store.SaveOAuthTokens("p1", "dropbox", "d-access", "d-refresh", "Bearer", nil); err != nil {
		t.Fatalf("save dropbox: %v", err)
	}
	google, err := store.GetOAuthTokens("p1", "google")
	if err != nil || google.AccessToken != "g-access" || google.RefreshToken != "g-refresh" || google.Provider != "google" {
		t.Fatalf("google tokens = %+v, err=%v", google, err)
	}
	dropbox, err := store.GetOAuthTokens("p1", "dropbox")
	if err != nil || dropbox.AccessToken != "d-access" {
		t.Fatalf("dropbox tokens = %+v, err=%v", dropbox, err)
	}
	all, err := store.GetAllOAuthTokens("p1")
	if err != nil || len(all) != 2 {
		t.Fatalf("GetAllOAuthTokens = %d, err=%v", len(all), err)
	}
	if err := store.SaveOAuthClientSecret("p1", "google", "google-secret"); err != nil {
		t.Fatalf("save google secret: %v", err)
	}
	if err := store.SaveOAuthClientSecret("p1", "dropbox", "dropbox-secret"); err != nil {
		t.Fatalf("save dropbox secret: %v", err)
	}
	if got, _ := store.GetOAuthClientSecret("p1", "google"); got != "google-secret" {
		t.Fatalf("google secret = %q", got)
	}
	if got, _ := store.GetOAuthClientSecret("p1", "dropbox"); got != "dropbox-secret" {
		t.Fatalf("dropbox secret = %q", got)
	}
}

func TestMigration011PreservesLegacyOAuthRows(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "legacy.db")
	db, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := db.Exec(`
		CREATE TABLE schema_migrations (id TEXT PRIMARY KEY, name TEXT NOT NULL, applied_at DATETIME NOT NULL);
		CREATE TABLE plugin_oauth (
			plugin_id                TEXT PRIMARY KEY,
			encrypted_access_token   TEXT NOT NULL DEFAULT '',
			encrypted_refresh_token  TEXT NOT NULL DEFAULT '',
			encrypted_client_secret  TEXT NOT NULL DEFAULT '',
			token_type               TEXT NOT NULL DEFAULT 'Bearer',
			expires_at               DATETIME,
			created_at               DATETIME NOT NULL,
			updated_at               DATETIME NOT NULL
		);
	`); err != nil {
		t.Fatalf("legacy schema: %v", err)
	}
	ids := []string{"001_initial", "002_x", "003_legacy_schema_reconcile", "004_refresh_tokens", "005_energy_reset_pending", "006_rooms", "007_timeline_source_plugin", "008_device_room_memory", "009_plugin_logs", "010_device_sample_rollups"}
	for _, id := range ids {
		if _, err := db.Exec(`INSERT INTO schema_migrations (id, name, applied_at) VALUES (?, 'legacy', CURRENT_TIMESTAMP)`, id); err != nil {
			t.Fatalf("seed migrations: %v", err)
		}
	}
	if _, err := db.Exec(`INSERT INTO plugin_oauth (plugin_id, encrypted_access_token, encrypted_refresh_token, token_type, created_at, updated_at) VALUES ('legacy-plugin', 'a', 'r', 'Bearer', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`); err != nil {
		t.Fatalf("seed legacy row: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	store, err := NewStore(dbPath, "secret")
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer store.Close()
	if ok, err := store.hasColumn("plugin_oauth", "provider"); err != nil || !ok {
		t.Fatalf("provider column present=%v err=%v", ok, err)
	}
	var provider, access string
	if err := store.db.QueryRow(`SELECT provider, encrypted_access_token FROM plugin_oauth WHERE plugin_id = 'legacy-plugin'`).Scan(&provider, &access); err != nil {
		t.Fatalf("legacy row lost: %v", err)
	}
	if provider != "" || access != "a" {
		t.Fatalf("legacy row provider=%q access=%q", provider, access)
	}
}

func TestOAuthStatusMigrationAppliedOnFreshStore(t *testing.T) {
	store, err := NewStore(":memory:", "secret")
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer store.Close()
	rows, err := store.db.Query(`PRAGMA table_info(plugin_oauth)`)
	if err != nil {
		t.Fatalf("table_info: %v", err)
	}
	defer rows.Close()
	// quick sanity that the fresh DB has the provider column
	found := false
	for rows.Next() {
		var cid, notnull, pk int
		var name, ctype string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			t.Fatalf("scan: %v", err)
		}
		if name == "provider" {
			found = true
		}
	}
	if !found {
		t.Fatal("fresh store missing plugin_oauth.provider")
	}
}
