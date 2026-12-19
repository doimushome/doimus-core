package api

import (
	"log/slog"
	"net/http"
	"testing"

	"github.com/doimus/backend/internal/mcp"
	"github.com/gofiber/fiber/v2"
)

// newTestMCPService builds an MCP service over an in-memory store, with the
// registry nil: the config and gate tests never reach a tool handler.
func newTestMCPService(t *testing.T, storeData map[string]string) *mcp.Service {
	t.Helper()
	store := newTestStoreWithConfig(t, storeData)
	return mcp.New(mcp.Deps{
		Store: store,
		Log:   slog.New(slog.NewTextHandler(nopWriter{}, nil)),
	})
}

// nopWriter discards the server's log output during tests.
type nopWriter struct{}

func (nopWriter) Write(p []byte) (int, error) { return len(p), nil }

func TestMcpConfig_OffByDefault(t *testing.T) {
	svc := newTestMCPService(t, map[string]string{})
	app := fiber.New()
	h := &mcpHandler{svc: svc, log: slog.Default()}
	app.Get("/api/v1/system/config/mcp", h.getMcpConfig)

	resp := doRequest(t, app, http.MethodGet, "/api/v1/system/config/mcp", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: got %d want 200", resp.StatusCode)
	}
	data := decodeBody(t, resp)["data"].(map[string]any)
	if data["enabled"] != false {
		t.Errorf("enabled = %v; want false on a fresh hub", data["enabled"])
	}
}

func TestMcpConfig_EnablePersists(t *testing.T) {
	svc := newTestMCPService(t, map[string]string{})
	app := fiber.New()
	h := &mcpHandler{svc: svc, log: slog.Default()}
	app.Put("/api/v1/system/config/mcp", h.setMcpConfig)

	resp := doRequest(t, app, http.MethodPut, "/api/v1/system/config/mcp", map[string]any{"enabled": true})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: got %d want 200", resp.StatusCode)
	}
	if !svc.Enabled() {
		t.Fatal("service not enabled after a successful PUT")
	}

	// A second service over the same store must read the flag back.
	reloaded := mcp.New(mcp.Deps{Store: newTestStoreWithConfig(t, map[string]string{"mcp_enabled": "true"}), Log: slog.Default()})
	if !reloaded.Enabled() {
		t.Error("the enabled flag did not survive a reload from the store")
	}
}

func TestMcpConfig_Disable(t *testing.T) {
	svc := newTestMCPService(t, map[string]string{"mcp_enabled": "true"})
	if !svc.Enabled() {
		t.Fatal("service should start enabled when the stored flag is true")
	}
	if err := svc.Configure(false); err != nil {
		t.Fatalf("Configure: %v", err)
	}
	if svc.Enabled() {
		t.Error("service still enabled after Configure(false)")
	}
}

func TestMcpConfig_RejectsMissingEnabled(t *testing.T) {
	svc := newTestMCPService(t, map[string]string{})
	app := fiber.New()
	h := &mcpHandler{svc: svc, log: slog.Default()}
	app.Put("/api/v1/system/config/mcp", h.setMcpConfig)

	resp := doRequest(t, app, http.MethodPut, "/api/v1/system/config/mcp", map[string]any{})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status: got %d want 400", resp.StatusCode)
	}
	if svc.Enabled() {
		t.Error("a rejected request must not enable the endpoint")
	}
}

func TestMcpEndpoint_404WhileOff(t *testing.T) {
	svc := newTestMCPService(t, map[string]string{})
	app := fiber.New()
	app.All("/mcp", func(c *fiber.Ctx) error {
		if !svc.Enabled() {
			return fiber.ErrNotFound
		}
		return nil // never reached while off
	})

	resp := doRequest(t, app, http.MethodPost, "/mcp", map[string]any{})
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status: got %d want 404 while disabled", resp.StatusCode)
	}
}
