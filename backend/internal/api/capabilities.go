package api

import (
	"github.com/doimus/backend/internal/capability"
	"github.com/gofiber/fiber/v2"
)

// capabilitiesHandler returns the hub's core capability vocabulary so clients
// and automations share one definition of common state keys.
// GET /api/v1/capabilities
func capabilitiesHandler(c *fiber.Ctx) error {
	return ok(c, fiber.Map{"capabilities": capability.All()})
}
