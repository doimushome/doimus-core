package api

import (
	"log/slog"

	"github.com/doimus/backend/internal/mcp"
	"github.com/gofiber/fiber/v2"
)

// mcpHandler exposes the MCP endpoint's on/off setting and the endpoint itself.
type mcpHandler struct {
	svc *mcp.Service
	log *slog.Logger
}

// getMcpConfig returns whether the MCP endpoint is enabled.
// GET /api/v1/system/config/mcp
func (h *mcpHandler) getMcpConfig(c *fiber.Ctx) error {
	resp := fiber.Map{"enabled": h.svc.Enabled()}
	if h.svc.Enabled() {
		resp["token"] = h.svc.Token()
	}
	return ok(c, resp)
}

// setMcpConfig turns the MCP endpoint on or off. It is off by default, and the
// endpoint answers 404 while off so it is not even discoverable.
// PUT /api/v1/system/config/mcp {"enabled": true}
func (h *mcpHandler) setMcpConfig(c *fiber.Ctx) error {
	var body struct {
		Enabled     *bool `json:"enabled"`
		RotateToken bool  `json:"rotate_token"`
	}
	if err := c.BodyParser(&body); err != nil || body.Enabled == nil {
		return badRequest(c, "enabled is required")
	}
	if err := h.svc.Configure(*body.Enabled); err != nil {
		return serverError(c, h.log, err)
	}
	if body.RotateToken {
		if _, err := h.svc.RotateToken(); err != nil {
			return serverError(c, h.log, err)
		}
	}
	resp := fiber.Map{"enabled": h.svc.Enabled()}
	if h.svc.Enabled() {
		resp["token"] = h.svc.Token()
	}
	return ok(c, resp)
}
