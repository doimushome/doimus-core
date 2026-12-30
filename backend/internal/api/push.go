package api

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/doimus/backend/internal/automation"
	"github.com/doimus/backend/internal/pushrelay"
	"github.com/gofiber/fiber/v2"
)

// pushHandler owns the built-in push service.
//
// Push is hub infrastructure rather than a plugin: the relay credential is a
// secret that belongs in the hub's encrypted config, not in a plugin's
// user-visible config form. The hub holds only a key scoped to its own devices,
// never a fleet-wide credential.
type pushHandler struct {
	relay  *pushrelay.Client
	engine *automation.Engine
	// pluginAction resolves a plugin-notification action token (see
	// plugin.Manager.ConsumePushAction). Tokens unknown to the automation engine
	// fall through to this resolver.
	pluginAction func(token string) error
	log          *slog.Logger
}

// getPushConfig returns the push configuration. The relay key is never included.
// GET /api/v1/push/config
func (h *pushHandler) getPushConfig(c *fiber.Ctx) error {
	return ok(c, h.relay.Status())
}

// setPushConfig enables or disables push and stores the alert rules and
// notification preferences.
//
// Enabling enrolls with the relay when the hub has no key yet; the relay assigns
// the hub id, so nothing fleet-wide is involved. Disabling clears the key, which
// makes re-enabling the recovery path if the relay ever loses this hub.
//
// PUT /api/v1/push/config
func (h *pushHandler) setPushConfig(c *fiber.Ctx) error {
	var body struct {
		Enabled     *bool                  `json:"enabled"`
		RelayURL    string                 `json:"relay_url"`
		Rules       []pushrelay.Rule       `json:"rules"`
		Preferences *pushrelay.Preferences `json:"preferences"`
	}
	if err := c.BodyParser(&body); err != nil {
		return badRequest(c, "invalid request body")
	}

	if body.Preferences != nil {
		if msg := body.Preferences.Validate(); msg != "" {
			return badRequest(c, msg)
		}
	}

	cfg := h.relay.Config()
	if body.RelayURL != "" {
		cfg.RelayURL = body.RelayURL
	}
	if body.Enabled != nil {
		cfg.Enabled = *body.Enabled
	}
	if body.Rules != nil {
		cfg.Rules = body.Rules
	}
	if body.Preferences != nil {
		prefs := *body.Preferences
		// Older app builds do not send the automation-run toggle or language;
		// keep the stored values instead of letting their absence reset them.
		if prefs.AutomationRunNotifications == nil {
			prefs.AutomationRunNotifications = cfg.Prefs.AutomationRunNotifications
		}
		if prefs.Language == "" {
			prefs.Language = cfg.Prefs.Language
		}
		cfg.Prefs = prefs
	}

	if err := h.relay.Configure(cfg); err != nil {
		return serverError(c, h.log, err)
	}

	// Configure clears the key when disabling, so this runs only on a first
	// enable or after a re-enable.
	if cfg.Enabled && !h.relay.Status().Enrolled {
		if err := h.relay.Enroll(context.Background()); err != nil {
			return serverError(c, h.log, err)
		}
	}

	return ok(c, h.relay.Status())
}

// registerPushToken records a device token with the relay, which is the path
// that actually delivers notifications.
//
// POST /api/v1/push/token
func (h *pushHandler) registerPushToken(c *fiber.Ctx) error {
	var body struct {
		Token    string `json:"token"`
		Platform string `json:"platform"`
		Language string `json:"language"`
	}
	if err := c.BodyParser(&body); err != nil {
		return badRequest(c, "invalid request body")
	}
	if body.Token == "" {
		return badRequest(c, "token is required")
	}
	if body.Platform == "" {
		body.Platform = "unknown"
	}
	// The app's language travels with its token registration, so changing the
	// phone language updates the hub's notification copy without a setting save.
	if body.Language != "" {
		h.relay.SetLanguage(body.Language)
	}

	// The relay client forwards when it can and remembers the token otherwise
	// (push off, or enabled but the key is still being minted), replaying it once
	// enrollment completes — so a token that races the enrollment is no longer
	// rejected and lost.
	if err := h.relay.RegisterDevice(context.Background(), body.Token, body.Platform); err != nil {
		return serverError(c, h.log, err)
	}

	status := h.relay.Status()
	return ok(c, fiber.Map{"status": "ok", "forwarded": status.Enabled && status.Enrolled})
}

// unregisterPushToken removes a device token from the relay. It is called when
// the app disconnects from this hub, so the old hub can no longer notify a
// phone that has moved on, and the token is free for a different hub to own.
//
// POST /api/v1/push/unregister
func (h *pushHandler) unregisterPushToken(c *fiber.Ctx) error {
	var body struct {
		Token    string `json:"token"`
		Platform string `json:"platform"`
	}
	if err := c.BodyParser(&body); err != nil {
		return badRequest(c, "invalid request body")
	}
	if body.Token == "" {
		return badRequest(c, "token is required")
	}
	if body.Platform == "" {
		return badRequest(c, "platform is required")
	}

	if err := h.relay.UnregisterDevice(context.Background(), body.Token, body.Platform); err != nil {
		return serverError(c, h.log, err)
	}

	return ok(c, fiber.Map{"status": "ok"})
}

// sendPush delivers a notification immediately, for automations and for manual
// testing from settings.
// POST /api/v1/push/send
func (h *pushHandler) sendPush(c *fiber.Ctx) error {
	var body struct {
		Title    string            `json:"title"`
		Body     string            `json:"body"`
		Data     map[string]string `json:"data"`
		Platform string            `json:"platform"`
		Urgent   bool              `json:"urgent"`
	}
	if err := c.BodyParser(&body); err != nil {
		return badRequest(c, "invalid request body")
	}
	if body.Title == "" && body.Body == "" {
		return badRequest(c, "title or body is required")
	}

	err := h.relay.Send(context.Background(), pushrelay.Notification{
		Title:    body.Title,
		Body:     body.Body,
		Data:     body.Data,
		Platform: body.Platform,
		Urgent:   body.Urgent,
	})
	if err != nil {
		return serverError(c, h.log, err)
	}

	return ok(c, fiber.Map{"status": "ok"})
}

// runPushAction resolves and burns a notification action token, running the
// write the button carried (e.g. arming the alarm). The token is single-use:
// a repeated tap or retried request answers 410 instead of acting twice.
// POST /api/v1/push/action
func (h *pushHandler) runPushAction(c *fiber.Ctx) error {
	var body struct {
		Token string `json:"token"`
	}
	if err := c.BodyParser(&body); err != nil {
		return badRequest(c, "invalid request body")
	}
	if body.Token == "" {
		return badRequest(c, "token is required")
	}

	resolved := false
	var lastErr error
	if h.engine != nil {
		if err := h.engine.ConsumePushAction(body.Token); err == nil {
			resolved = true
		} else {
			lastErr = err
		}
	}
	if !resolved && h.pluginAction != nil {
		if err := h.pluginAction(body.Token); err == nil {
			resolved = true
		} else {
			lastErr = err
		}
	}
	if !resolved {
		if lastErr == nil {
			lastErr = fmt.Errorf("unknown or already used action")
		}
		msg := lastErr.Error()
		return c.Status(fiber.StatusGone).JSON(apiResponse{Error: &msg})
	}
	return ok(c, fiber.Map{"status": "ok"})
}
