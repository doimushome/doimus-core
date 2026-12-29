package api

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/doimus/backend/internal/plugin"
	"github.com/doimus/backend/internal/registry"
	"github.com/gofiber/fiber/v2"
	_ "github.com/mattn/go-sqlite3"
)

// ─── helpers ──────────────────────────────────────────────────────────────────

// newTestManager builds a plugin.Manager backed by in-memory SQLite.
// git clone calls will fail in test environments — tests focus on the HTTP
// layer and input validation, not actual git execution.
func newTestManager(t *testing.T) *plugin.Manager {
	t.Helper()
	store, err := registry.NewStore(":memory:", "")
	if err != nil {
		t.Fatalf("registry.NewStore: %v", err)
	}
	reg, err := registry.NewRegistry(store)
	if err != nil {
		t.Fatalf("registry.NewRegistry: %v", err)
	}
	hub := NewHub(slog.New(slog.DiscardHandler))
	mgr, err := plugin.NewManager(store, reg, hub, "node", t.TempDir(), t.TempDir(), 0, 0, false, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("plugin.NewManager: %v", err)
	}
	return mgr
}

// pluginApp builds a minimal Fiber app mounting the plugins handler without JWT.
func pluginApp(mgr *plugin.Manager) *fiber.App {
	app := fiber.New(fiber.Config{ErrorHandler: func(c *fiber.Ctx, err error) error {
		code := fiber.StatusInternalServerError
		if e, ok := err.(*fiber.Error); ok {
			code = e.Code
		}
		msg := err.Error()
		return c.Status(code).JSON(apiResponse{Error: &msg})
	}})

	ph := &pluginsHandler{manager: mgr, catalog: nil, hub: NewHub(slog.New(slog.DiscardHandler)), log: slog.New(slog.DiscardHandler)}
	app.Post("/plugins/install", ph.installPlugin)
	app.Patch("/plugins/:id/config", ph.updatePluginConfig)
	app.Delete("/plugins/:id", ph.deletePlugin)
	app.Put("/plugins/:id/update", ph.updatePlugin)
	app.Get("/plugins", ph.listPlugins)
	app.Get("/plugins/updates", ph.checkPluginUpdates)
	return app
}

// rawRequest builds an *http.Request with a raw string body.
func rawRequest(t *testing.T, method, path, rawBody string) *http.Request {
	t.Helper()
	req := httptest.NewRequest(method, path, bytes.NewBufferString(rawBody))
	req.Header.Set("Content-Type", "application/json")
	return req
}

// ─── TestInstallPlugin_InvalidPackageName ────────────────────────────────────

// TestInstallPlugin_MissingPackageName verifies that a request without a package
// name is rejected with HTTP 400.
func TestInstallPlugin_MissingPackageName(t *testing.T) {
	mgr := newTestManager(t)
	app := pluginApp(mgr)

	resp := doRequest(t, app, http.MethodPost, "/plugins/install",
		map[string]any{"repository": "https://github.com/doimushome/doimus-test"})

	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status: got %d want 400 for missing package name", resp.StatusCode)
	}
}

func TestInstallPlugin_MissingRepository(t *testing.T) {
	mgr := newTestManager(t)
	app := pluginApp(mgr)

	resp := doRequest(t, app, http.MethodPost, "/plugins/install",
		map[string]any{"package": "doimus-test"})

	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status: got %d want 400 for missing repository URL", resp.StatusCode)
	}
}

func TestInstallPlugin_InvalidPackageName_ShellInjection(t *testing.T) {
	mgr := newTestManager(t)
	app := pluginApp(mgr)

	resp := doRequest(t, app, http.MethodPost, "/plugins/install",
		map[string]any{"package": "legit; rm -rf /", "repository": "https://github.com/doimushome/doimus-test"})

	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status: got %d want 400 for shell-injection package name", resp.StatusCode)
	}
}

func TestInstallPlugin_EmptyPackageName(t *testing.T) {
	mgr := newTestManager(t)
	app := pluginApp(mgr)

	resp := doRequest(t, app, http.MethodPost, "/plugins/install",
		map[string]any{"package": "", "repository": "https://github.com/doimushome/doimus-test"})

	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status: got %d want 400 for empty package name", resp.StatusCode)
	}
}

// A scoped npm package name reaches Install (it has none of the characters the
// handler screens for) and is rejected by the hub's own directory-name rule. It
// must surface as 400, not 500 — a bad registry entry is the caller's problem.
// This is exactly how installing Ring from the app used to fail.
func TestInstallPlugin_ScopedPackageNameIsBadRequest(t *testing.T) {
	mgr := newTestManager(t)
	app := pluginApp(mgr)

	resp := doRequest(t, app, http.MethodPost, "/plugins/install",
		map[string]any{"package": "@doimus/ring", "repository": "https://github.com/doimushome/doimus-ring"})

	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status: got %d want 400 for scoped package name", resp.StatusCode)
	}
	body := decodeBody(t, resp)
	msg, _ := body["error"].(string)
	if !strings.Contains(msg, "invalid plugin name") {
		t.Errorf("error should explain the package name is invalid, got %q", msg)
	}
}

// A non-https repository is likewise a caller error, not a server fault.
func TestInstallPlugin_NonHTTPSRepositoryIsBadRequest(t *testing.T) {
	mgr := newTestManager(t)
	app := pluginApp(mgr)

	resp := doRequest(t, app, http.MethodPost, "/plugins/install",
		map[string]any{"package": "doimus-test", "repository": "git@github.com:doimushome/doimus-test"})

	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status: got %d want 400 for non-https repository", resp.StatusCode)
	}
}

// TestInstallPlugin_PathTraversal verifies that package names with ".." are rejected.
func TestInstallPlugin_PathTraversal(t *testing.T) {
	mgr := newTestManager(t)
	app := pluginApp(mgr)

	resp := doRequest(t, app, http.MethodPost, "/plugins/install",
		map[string]any{"package": "../evil", "repository": "https://github.com/doimushome/doimus-test"})

	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status: got %d want 400 for path-traversal package name", resp.StatusCode)
	}
}

// ─── TestInstallPlugin_ValidPackageName ──────────────────────────────────────

// TestInstallPlugin_ValidRequest verifies that a legitimate install request
// passes HTTP-layer validation. Actual git clone will fail in test environments,
// so we accept 500 (git not available) as a valid outcome.
func TestInstallPlugin_ValidRequest(t *testing.T) {
	mgr := newTestManager(t)
	app := pluginApp(mgr)

	resp := doRequest(t, app, http.MethodPost, "/plugins/install",
		map[string]any{
			"package":    "doimus-test",
			"repository": "https://github.com/doimushome/doimus-test",
		})

	// Must NOT be 400 (validation rejection).
	if resp.StatusCode == http.StatusBadRequest {
		body := decodeBody(t, resp)
		t.Errorf("valid install request rejected with 400: %v", body["error"])
	}
	// Acceptable: 201 (installed), 500 (git unavailable).
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusInternalServerError {
		t.Errorf("unexpected status %d for valid install request", resp.StatusCode)
	}
}

// ─── TestUpdatePluginConfig ───────────────────────────────────────────────────

// TestUpdatePluginConfig_Success verifies PATCH /plugins/:id/config returns 200
// for a valid, pre-installed plugin. Requires a successful install, which needs
// git available — skipped otherwise.
func TestUpdatePluginConfig_Success(t *testing.T) {
	mgr := newTestManager(t)
	app := pluginApp(mgr)

	pkg := "doimus-config-test-" + strings.ReplaceAll(
		time.Now().Format("150405.000"), ":", "")

	installResp := doRequest(t, app, http.MethodPost, "/plugins/install",
		map[string]any{
			"package":    pkg,
			"repository": "https://github.com/doimushore/" + pkg,
		})
	if installResp.StatusCode != http.StatusCreated {
		t.Skip("git not available; skipping config-update success test")
	}

	installBody := decodeBody(t, installResp)
	id := installBody["data"].(map[string]any)["id"].(string)

	resp := doRequest(t, app, http.MethodPatch, "/plugins/"+id+"/config",
		map[string]any{"config": map[string]any{"host": "192.168.1.100", "port": 9000}})

	if resp.StatusCode != http.StatusOK {
		t.Errorf("status: got %d want 200 for config update", resp.StatusCode)
	}
	body := decodeBody(t, resp)
	data := body["data"].(map[string]any)
	cfg, ok := data["config"].(map[string]any)
	if !ok {
		t.Fatalf("expected config map in response, got %T", data["config"])
	}
	if cfg["host"] != "192.168.1.100" {
		t.Errorf("config.host: got %v want 192.168.1.100", cfg["host"])
	}
}

// TestUpdatePluginConfig_NotFound verifies PATCH /plugins/:id/config returns 404
// for an unknown plugin ID.
func TestUpdatePluginConfig_NotFound(t *testing.T) {
	mgr := newTestManager(t)
	app := pluginApp(mgr)

	resp := doRequest(t, app, http.MethodPatch, "/plugins/nonexistent-id/config",
		map[string]any{"config": map[string]any{"key": "value"}})

	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("status: got %d want 404 for unknown plugin ID", resp.StatusCode)
	}
}

// TestUpdatePluginConfig_InvalidBody verifies PATCH /plugins/:id/config returns 400
// for malformed JSON.
func TestUpdatePluginConfig_InvalidBody(t *testing.T) {
	mgr := newTestManager(t)
	app := pluginApp(mgr)

	req := rawRequest(t, http.MethodPatch, "/plugins/some-id/config", "not-json")
	resp, err := app.Test(req, -1)
	if err != nil {
		t.Fatalf("app.Test: %v", err)
	}
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status: got %d want 400 for malformed body", resp.StatusCode)
	}
}

// ─── TestRemovePlugin ────────────────────────────────────────────────────────

// TestRemovePlugin_NotFound verifies DELETE /plugins/:id returns 404 for an
// unknown plugin ID.
func TestRemovePlugin_NotFound(t *testing.T) {
	mgr := newTestManager(t)
	app := pluginApp(mgr)

	resp := doRequest(t, app, http.MethodDelete, "/plugins/ghost-plugin", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("status: got %d want 404 for unknown plugin", resp.StatusCode)
	}
}

// TestRemovePlugin_Success verifies that a successfully installed plugin can be
// deleted and returns 200 with {deleted: true}. Requires a successful install,
// which needs git available — skipped otherwise.
func TestRemovePlugin_Success(t *testing.T) {
	mgr := newTestManager(t)
	app := pluginApp(mgr)

	pkg := "doimus-remove-test-" + strings.ReplaceAll(
		time.Now().Format("150405.000"), ":", "")

	installResp := doRequest(t, app, http.MethodPost, "/plugins/install",
		map[string]any{
			"package":    pkg,
			"repository": "https://github.com/doimushore/" + pkg,
		})
	if installResp.StatusCode != http.StatusCreated {
		t.Skip("git not available; skipping remove-success test")
	}

	installBody := decodeBody(t, installResp)
	id := installBody["data"].(map[string]any)["id"].(string)

	resp := doRequest(t, app, http.MethodDelete, "/plugins/"+id, nil)
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status: got %d want 200 for delete", resp.StatusCode)
	}
	body := decodeBody(t, resp)
	data := body["data"].(map[string]any)
	if data["deleted"] != true {
		t.Errorf("deleted flag: got %v want true", data["deleted"])
	}

	// Confirm a second delete returns 404.
	resp2 := doRequest(t, app, http.MethodDelete, "/plugins/"+id, nil)
	if resp2.StatusCode != http.StatusNotFound {
		t.Errorf("second delete: got %d want 404", resp2.StatusCode)
	}
}

// ─── TestCheckPluginUpdates ──────────────────────────────────────────────────

// TestCheckPluginUpdates_Empty verifies the updates endpoint answers with an
// array (not null) when no plugins are installed.
func TestCheckPluginUpdates_Empty(t *testing.T) {
	mgr := newTestManager(t)
	app := pluginApp(mgr)

	resp := doRequest(t, app, http.MethodGet, "/plugins/updates", nil)
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status: got %d want 200", resp.StatusCode)
	}
	body := decodeBody(t, resp)
	data, ok := body["data"].([]any)
	if !ok {
		t.Fatalf("data is %T, want array", body["data"])
	}
	if len(data) != 0 {
		t.Errorf("len(data) = %d, want 0", len(data))
	}
}
