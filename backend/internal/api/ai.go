package api

import (
	"fmt"
	"log/slog"
	"strings"
	"sync"

	"github.com/doimus/backend/config"
	"github.com/doimus/backend/internal/ai"
	"github.com/doimus/backend/internal/registry"
	"github.com/gofiber/fiber/v2"
)

// newAIHandler creates an AI handler wired to the device registry and engine.
func newAIHandler(engine *ai.Engine, reg *registry.Registry, hub *Hub, forwarder aiCommandForwarder, log *slog.Logger) *aiHandler {
	return &aiHandler{
		engine:    engine,
		reg:       reg,
		hub:       hub,
		forwarder: forwarder,
		log:       log,
	}
}

type aiCommandForwarder interface {
	SetValueToDevice(deviceID, key string, value any)
	BroadcastHubDeviceState(deviceID string, state map[string]any)
}

// aiHandler groups AI command endpoints.
type aiHandler struct {
	engine    *ai.Engine
	reg       *registry.Registry
	hub       *Hub
	forwarder aiCommandForwarder
	log       *slog.Logger

	// configMu keeps a policy change's disk write and runtime apply together,
	// so concurrent requests cannot persist one value and apply another.
	configMu sync.Mutex
}

func (h *aiHandler) devices() []*ai.DeviceEntry {
	registered := h.reg.GetAll()
	devices := make([]*ai.DeviceEntry, 0, len(registered))
	for _, d := range registered {
		devices = append(devices, &ai.DeviceEntry{
			ID:           d.ID,
			Name:         d.Name,
			Type:         string(d.Type),
			Capabilities: d.Capabilities,
			State:        d.State,
		})
	}
	return devices
}

// HandleCommand receives natural language text and returns the AI's classification.
// POST /api/v1/ai/command
func (h *aiHandler) HandleCommand(c *fiber.Ctx) error {
	var body struct {
		Text   string `json:"text"`
		Warmup bool   `json:"warmup"`
	}
	if err := c.BodyParser(&body); err != nil || strings.TrimSpace(body.Text) == "" {
		return badRequest(c, "text is required")
	}
	if !h.engine.Ready() {
		msg := "AI engine is not ready"
		return c.Status(fiber.StatusServiceUnavailable).JSON(apiResponse{Error: &msg})
	}

	// Warmup turns run inference to pay prefill, then discard everything:
	// no history, no device writes. The sheet fires one on open so the
	// first real turn reuses the warm state.
	if body.Warmup {
		if _, err := h.engine.Classify(strings.TrimSpace(body.Text), ai.BuildToolSet(nil), nil); err != nil {
			return serverError(c, h.log, fmt.Errorf("AI warmup: %w", err))
		}
		h.engine.ResetHistory()
		return ok(c, fiber.Map{"warmed": true})
	}

	result := h.engine.Execute(strings.TrimSpace(body.Text), h.devices())
	if result.Error != "" {
		return serverError(c, h.log, fmt.Errorf("%s", result.Error))
	}
	if err := h.applyActions(result.Actions); err != nil {
		return serverError(c, h.log, err)
	}
	return ok(c, aiResultMap(result))
}

// HandleConfirm applies calls the user explicitly confirmed. The calls are
// re-validated by the engine; no inference is re-run.
// POST /api/v1/ai/confirm
func (h *aiHandler) HandleConfirm(c *fiber.Ctx) error {
	var body struct {
		Commands []ai.FunctionCall `json:"commands"`
	}
	if err := c.BodyParser(&body); err != nil || len(body.Commands) == 0 {
		return badRequest(c, "commands are required")
	}
	result := h.engine.ApplyCalls(body.Commands, h.devices())
	if result.Error != "" {
		return serverError(c, h.log, fmt.Errorf("%s", result.Error))
	}
	if err := h.applyActions(result.Actions); err != nil {
		return serverError(c, h.log, err)
	}
	return ok(c, aiResultMap(result))
}

func (h *aiHandler) applyActions(actions []ai.Command) error {
	for _, action := range actions {
		state := make(map[string]any, len(action.State))
		for key, value := range action.State {
			state[key] = value
		}
		updated, err := h.reg.UpdateState(action.DeviceID, state)
		if err != nil {
			return fmt.Errorf("apply AI command to %q: %w", action.DeviceID, err)
		}
		if h.forwarder != nil {
			for key, value := range state {
				h.forwarder.SetValueToDevice(action.DeviceID, key, value)
			}
			h.forwarder.BroadcastHubDeviceState(action.DeviceID, state)
		}
		if h.hub != nil {
			h.hub.Broadcast("device_updated", updated)
		}
	}
	return nil
}

func aiResultMap(result ai.ExecutionResult) fiber.Map {
	return fiber.Map{
		"commands":   result.Commands,
		"applied":    result.Applied,
		"pending":    result.Pending,
		"confidence": result.Confidence,
		"response":   result.Response,
		"refused":    result.Refused,
	}
}

// HandleGetConfig reports the AI control policy. GET /api/v1/ai/config
func (h *aiHandler) HandleGetConfig(c *fiber.Ctx) error {
	return ok(c, fiber.Map{
		"allow_sensitive_control": h.engine.ConfigSnapshot().AllowSensitiveControl,
	})
}

// HandleSetConfig persists and immediately applies the AI control policy.
// PUT /api/v1/ai/config
func (h *aiHandler) HandleSetConfig(c *fiber.Ctx) error {
	var body struct {
		AllowSensitiveControl *bool `json:"allow_sensitive_control"`
	}
	if err := c.BodyParser(&body); err != nil || body.AllowSensitiveControl == nil {
		return badRequest(c, "allow_sensitive_control is required")
	}
	allow := *body.AllowSensitiveControl
	h.configMu.Lock()
	defer h.configMu.Unlock()
	if err := config.SetAIAllowSensitive(config.ConfigFilePath(), allow); err != nil {
		return serverError(c, h.log, fmt.Errorf("persist AI config: %w", err))
	}
	cfg := h.engine.ConfigSnapshot()
	cfg.AllowSensitiveControl = allow
	h.engine.SetConfig(cfg)
	if h.log != nil {
		h.log.Info("AI control policy changed", "allow_sensitive_control", allow)
	}
	return ok(c, fiber.Map{"allow_sensitive_control": allow})
}

// HandleStatus reports whether Needle is loaded and ready.
// GET /api/v1/ai/status
func (h *aiHandler) HandleStatus(c *fiber.Ctx) error {
	return ok(c, fiber.Map{
		"ready":                h.engine.Ready(),
		"confidence_threshold": ai.MinExecuteConfidence,
	})
}
