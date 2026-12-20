package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v2"
)

// A JWT carrying a scope other than admin must not pass the admin middleware:
// this is what keeps a narrowly scoped token (e.g. an agent/MCP credential
// minted as a JWT) out of admin routes such as restore, plugin install and
// PIN rotation.
func TestJwtMiddleware_RejectsNonAdminScope(t *testing.T) {
	const secret = "scope-test-secret"
	app := fiber.New()
	app.Get("/admin", jwtMiddleware(secret, newAuthState()), func(c *fiber.Ctx) error {
		return c.SendString("ok")
	})

	adminToken, err := issueJWT(secret)
	if err != nil {
		t.Fatalf("issueJWT: %v", err)
	}
	narrowToken, err := issueJWTWithScope(secret, "mcp")
	if err != nil {
		t.Fatalf("issueJWTWithScope: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/admin", nil)
	req.Header.Set("Authorization", "Bearer "+adminToken)
	resp, err := app.Test(req)
	if err != nil {
		t.Fatalf("admin request: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("admin token status = %d; want 200", resp.StatusCode)
	}

	req = httptest.NewRequest(http.MethodGet, "/admin", nil)
	req.Header.Set("Authorization", "Bearer "+narrowToken)
	resp, err = app.Test(req)
	if err != nil {
		t.Fatalf("narrow request: %v", err)
	}
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("narrow-scope token status = %d; want 403", resp.StatusCode)
	}
}

// Only backup restore may carry a body above the default cap; every other
// endpoint rejects an oversized Content-Length before reading it.
func TestLimitNonRestoreBody(t *testing.T) {
	app := fiber.New(fiber.Config{BodyLimit: 32 << 20})
	app.Use(limitNonRestoreBody)
	app.Post("/api/v1/devices/bulk-set", func(c *fiber.Ctx) error { return c.SendString("ok") })
	app.Post("/api/v1/system/restore", func(c *fiber.Ctx) error { return c.SendString("ok") })

	big := strings.Repeat("x", maxDefaultBodyBytes+1)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/devices/bulk-set", strings.NewReader(big))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req, -1)
	if err != nil {
		t.Fatalf("oversized request: %v", err)
	}
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized non-restore status = %d; want 413", resp.StatusCode)
	}

	req = httptest.NewRequest(http.MethodPost, "/api/v1/system/restore", strings.NewReader(big))
	req.Header.Set("Content-Type", "multipart/form-data")
	resp, err = app.Test(req, -1)
	if err != nil {
		t.Fatalf("restore request: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("oversized restore status = %d; want 200 (restore keeps the large limit)", resp.StatusCode)
	}
}
