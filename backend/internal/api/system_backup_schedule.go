package api

import (
	"context"
	"log/slog"
	"time"

	"github.com/doimus/backend/internal/backup"
	"github.com/gofiber/fiber/v2"
)

type systemBackupScheduleHandler struct {
	svc *backup.Service
	log *slog.Logger
}

func (h *systemBackupScheduleHandler) get(c *fiber.Ctx) error {
	view, err := h.svc.View()
	if err != nil {
		return serverError(c, h.log, err)
	}
	return ok(c, view)
}

func (h *systemBackupScheduleHandler) put(c *fiber.Ctx) error {
	cfg := backup.DefaultScheduleConfig()
	if err := c.BodyParser(&cfg); err != nil {
		return badRequest(c, "invalid request body")
	}
	view, err := h.svc.UpdateConfig(cfg)
	if err != nil {
		return badRequest(c, err.Error())
	}
	return ok(c, view)
}

func (h *systemBackupScheduleHandler) run(c *fiber.Ctx) error {
	started, message, err := h.svc.RunNow()
	if err != nil {
		return serverError(c, h.log, err)
	}
	return ok(c, fiber.Map{"started": started, "message": message})
}

func (h *systemBackupScheduleHandler) test(c *fiber.Ctx) error {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	message, err := h.svc.TestDestination(ctx)
	if err != nil {
		h.log.Warn("backup destination test failed", "error", err)
		return ok(c, fiber.Map{"ok": false, "message": err.Error()})
	}
	return ok(c, fiber.Map{"ok": true, "message": message})
}
