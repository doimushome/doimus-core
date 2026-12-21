package api

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/doimus/backend/internal/backup"
	"github.com/doimus/backend/internal/registry"
	"github.com/gofiber/fiber/v2"
)

func newBackupScheduleTestHandler(t *testing.T) (*systemBackupScheduleHandler, *registry.Store) {
	t.Helper()
	dir := t.TempDir()
	store, err := registry.NewStore(":memory:", "hub-secret")
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	svc := backup.NewService(backup.ServiceConfig{
		Store:         store,
		DBPath:        filepath.Join(dir, "doimus.db"),
		ConfigPath:    filepath.Join(dir, "config.yaml"),
		Version:       "1.0.0",
		InstallDir:    filepath.Join(dir, "plugins"),
		PluginDataDir: filepath.Join(dir, "plugin-data"),
		DataDir:       dir,
		Log:           slog.New(slog.DiscardHandler),
	})
	return &systemBackupScheduleHandler{svc: svc, log: slog.New(slog.DiscardHandler)}, store
}

func backupScheduleTestApp(h *systemBackupScheduleHandler) *fiber.App {
	app := fiber.New()
	app.Get("/system/backup/schedule", h.get)
	app.Put("/system/backup/schedule", h.put)
	app.Post("/system/backup/schedule/run", h.run)
	app.Post("/system/backup/schedule/test", h.test)
	return app
}

func TestSystemBackupScheduleRedactionAndSecretPreservation(t *testing.T) {
	h, store := newBackupScheduleTestHandler(t)
	app := backupScheduleTestApp(h)

	cfg := backup.DefaultScheduleConfig()
	cfg.Enabled = true
	cfg.Mode = "safe"
	cfg.Passphrase = "pass-secret"
	cfg.Destination = "s3"
	cfg.S3 = backup.S3Config{
		Endpoint:        "https://r2.example.com",
		Region:          "auto",
		Bucket:          "bucket-1",
		Prefix:          "doimus-backups/",
		AccessKeyID:     "AKIA-TEST",
		SecretAccessKey: "s3-secret",
	}

	resp := doRequest(t, app, http.MethodPut, "/system/backup/schedule", cfg)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT status = %d (%v)", resp.StatusCode, decodeBody(t, resp))
	}
	data, _ := decodeBody(t, resp)["data"].(map[string]any)
	configView, _ := data["config"].(map[string]any)
	s3View, _ := configView["s3"].(map[string]any)
	if s3View["secret_access_key"] != registry.SecretSentinel || configView["passphrase"] != registry.SecretSentinel {
		t.Fatalf("PUT response did not redact secrets: %v", configView)
	}
	saved, err := backup.LoadScheduleConfig(store)
	if err != nil {
		t.Fatal(err)
	}
	if saved.S3.SecretAccessKey != "s3-secret" || saved.Passphrase != "pass-secret" {
		t.Fatalf("secrets not stored: %+v", saved)
	}

	// Send the redacted config back with a changed bucket: sentinel keeps the secrets.
	cfg.S3.Bucket = "bucket-2"
	cfg.S3.SecretAccessKey = registry.SecretSentinel
	cfg.Passphrase = registry.SecretSentinel
	resp = doRequest(t, app, http.MethodPut, "/system/backup/schedule", cfg)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("sentinel PUT status = %d (%v)", resp.StatusCode, decodeBody(t, resp))
	}
	saved, _ = backup.LoadScheduleConfig(store)
	if saved.S3.Bucket != "bucket-2" || saved.S3.SecretAccessKey != "s3-secret" || saved.Passphrase != "pass-secret" {
		t.Fatalf("sentinel merge failed: %+v", saved)
	}

	resp = doRequest(t, app, http.MethodGet, "/system/backup/schedule", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET status = %d", resp.StatusCode)
	}
	getData, _ := decodeBody(t, resp)["data"].(map[string]any)
	status, _ := getData["status"].(map[string]any)
	if _, ok := status["running"]; !ok {
		t.Fatalf("status missing running: %v", status)
	}
	if _, ok := status["next_run_at"]; !ok {
		t.Fatalf("status missing next_run_at: %v", status)
	}

	// Invalid migration config is a 400 with a readable message.
	cfg.Mode = "migration"
	cfg.Passphrase = ""
	resp = doRequest(t, app, http.MethodPut, "/system/backup/schedule", cfg)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid PUT status = %d; want 400", resp.StatusCode)
	}
	body := decodeBody(t, resp)
	if msg, _ := body["error"].(string); msg == "" {
		t.Fatalf("missing validation message: %v", body)
	}
}

func TestSystemBackupScheduleTestAndRunHandlers(t *testing.T) {
	webdav := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "MKCOL":
			w.WriteHeader(http.StatusMethodNotAllowed)
		case "PROPFIND":
			w.WriteHeader(http.StatusMultiStatus)
			io.WriteString(w, `<d:multistatus xmlns:d="DAV:"><d:response><d:href>/backups/</d:href></d:response></d:multistatus>`)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer webdav.Close()

	h, _ := newBackupScheduleTestHandler(t)
	app := backupScheduleTestApp(h)

	cfg := backup.DefaultScheduleConfig()
	cfg.Enabled = false
	cfg.Timezone = "UTC"
	cfg.Destination = "webdav"
	cfg.WebDAV = backup.WebDAVConfig{
		URL:      webdav.URL + "/backups/",
		Username: "user",
		Password: "pass",
	}
	resp := doRequest(t, app, http.MethodPut, "/system/backup/schedule", cfg)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT webdav status = %d (%v)", resp.StatusCode, decodeBody(t, resp))
	}

	resp = doRequest(t, app, http.MethodPost, "/system/backup/schedule/test", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("test status = %d", resp.StatusCode)
	}
	testData, _ := decodeBody(t, resp)["data"].(map[string]any)
	if testData["ok"] != true {
		t.Fatalf("destination test failed: %v", testData)
	}

	// Unconfigured handler returns started=false instead of a server error.
	empty, _ := newBackupScheduleTestHandler(t)
	emptyApp := backupScheduleTestApp(empty)
	resp = doRequest(t, emptyApp, http.MethodPost, "/system/backup/schedule/run", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("run status = %d", resp.StatusCode)
	}
	runData, _ := decodeBody(t, resp)["data"].(map[string]any)
	if runData["started"] != false || runData["message"] == "" {
		t.Fatalf("unexpected run response: %v", runData)
	}
}
