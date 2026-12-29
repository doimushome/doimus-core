package api

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/doimus/backend/internal/catalog"
	"github.com/doimus/backend/internal/plugin"
	"github.com/doimus/backend/internal/registry"
	"github.com/gofiber/fiber/v2"
)

// dangerousChars lists characters that must never appear in a plugin name or
// repository URL — shell injection and backtick/substitution.
// Path traversal is checked separately.
const dangerousChars = "\n\r\000" + ` \;|&` + "`" + `$`

// pluginsHandler groups all plugin-related route handlers.
type pluginsHandler struct {
	manager *plugin.Manager
	catalog *catalog.Fetcher
	hub     *Hub
	store   *registry.Store
	reg     *registry.Registry
	log     *slog.Logger
}

// getPluginActivity returns the last 24h of changes this plugin forced on
// other devices, with the target device name attached.
// GET /api/v1/plugins/:id/activity
func (h *pluginsHandler) getPluginActivity(c *fiber.Ctx) error {
	id := c.Params("id")
	if h.reg == nil {
		return ok(c, []registry.DeviceTimelineEntry{})
	}
	entries, err := h.reg.GetPluginTimeline(id)
	if err != nil {
		return serverError(c, h.log, err)
	}
	return ok(c, entries)
}

// listPlugins returns all installed plugins.
// GET /api/v1/plugins
func (h *pluginsHandler) listPlugins(c *fiber.Ctx) error {
	plugins := h.manager.GetAll()
	if plugins == nil {
		plugins = []*plugin.Plugin{}
	}
	return ok(c, plugins)
}

// checkPluginUpdates reports, per installed plugin, whether its repository's
// default-branch HEAD has moved past the installed commit.
// GET /api/v1/plugins/updates
func (h *pluginsHandler) checkPluginUpdates(c *fiber.Ctx) error {
	return ok(c, h.manager.CheckUpdates())
}

// installPlugin clones a plugin repository and starts the plugin sandbox.
// POST /api/v1/plugins/install
//
//	body: { "package": "...", "repository": "https://github.com/...", "config": {...} }
//	repository is the git URL to clone. Required.
func (h *pluginsHandler) installPlugin(c *fiber.Ctx) error {
	var body struct {
		Package    string         `json:"package"`
		Repository string         `json:"repository"`
		Config     map[string]any `json:"config"`
	}
	if err := c.BodyParser(&body); err != nil {
		return badRequest(c, "invalid request body")
	}
	if body.Package == "" {
		return badRequest(c, "package name is required")
	}
	if body.Repository == "" {
		return badRequest(c, "repository URL is required")
	}
	if strings.Contains(body.Package, "..") {
		return badRequest(c, "package name contains invalid path traversal")
	}
	if strings.ContainsAny(body.Package, dangerousChars) {
		return badRequest(c, "package name contains invalid characters")
	}
	if strings.ContainsAny(body.Repository, dangerousChars) {
		return badRequest(c, "repository URL contains invalid characters")
	}
	if body.Config == nil {
		body.Config = map[string]any{}
	}

	h.log.Info("plugin install requested",
		"package", body.Package,
		"repository", body.Repository,
		"remote_ip", c.IP(),
		"user_agent", c.Get("User-Agent"),
	)

	p, err := h.manager.Install(body.Package, body.Repository, body.Config)
	if err != nil {
		h.log.Warn("plugin install failed",
			"package", body.Package,
			"error", err,
		)
		if strings.Contains(err.Error(), "already installed") {
			msg := err.Error()
			return c.Status(fiber.StatusConflict).JSON(apiResponse{Error: &msg})
		}
		// A package name or repository the caller got wrong is a 400, not a
		// server fault — otherwise a registry entry with a bad package name
		// (e.g. an npm scope) surfaces to the app as an unexplained 500.
		if errors.Is(err, plugin.ErrInvalidPackageName) || errors.Is(err, plugin.ErrInvalidRepositoryURL) {
			return badRequest(c, err.Error())
		}
		return serverError(c, h.log, err)
	}
	h.log.Info("plugin install completed",
		"package", body.Package,
		"plugin_id", p.ID,
		"status", p.Status,
	)
	// Installs carry an (often empty) config and are not blocked on it — the app
	// configures the plugin right after, and that save is validated strictly.
	// Report what did not match so a bad install is visible in the logs.
	for _, e := range h.validatePluginConfig(p.ID, body.Config, registry.ValidateProvided) {
		h.log.Warn("plugin installed with a config that does not match its schema",
			"plugin_id", p.ID,
			"path", e.Path,
			"code", e.Code,
		)
	}
	h.hub.Broadcast("plugin_installed", p)
	return created(c, p)
}

// updatePluginConfig updates the config of an installed plugin without reinstalling.
// PATCH /api/v1/plugins/:id/config
//
// The submitted config is validated against the plugin's config.schema.json
// before it is stored: a value the app should not have produced (wrong type, out
// of range, missing required, unknown enum) comes back as a 422 listing the
// offending field paths, so the form can point at the field instead of silently
// saving something the plugin cannot use.
//
// Secrets arrive redacted (see registry.SecretSentinel); the stored values are
// restored here so a save that did not touch a secret keeps the real one.
func (h *pluginsHandler) updatePluginConfig(c *fiber.Ctx) error {
	id := c.Params("id")
	var body struct {
		Config map[string]any `json:"config"`
	}
	if err := c.BodyParser(&body); err != nil {
		return badRequest(c, "invalid request body")
	}
	if body.Config == nil {
		body.Config = map[string]any{}
	}

	cfg := body.Config
	if current, err := h.manager.GetByID(id); err == nil && current != nil {
		cfg = registry.RestoreConfigSecrets(current.Config, cfg)
		if errs := h.validatePluginConfig(id, cfg, registry.ValidateFull); len(errs) > 0 {
			return configValidationError(c, errs)
		}
	}

	p, err := h.manager.UpdateConfig(id, cfg)
	if err != nil {
		if p == nil {
			return notFound(c, err.Error())
		}
		return serverError(c, h.log, err)
	}
	h.hub.Broadcast("plugin_config_updated", p)
	return ok(c, p)
}

// validatePluginConfig checks a config against the plugin's schema, logging
// (but not blocking on) undeclared keys. It returns the problems that must stop
// a save.
func (h *pluginsHandler) validatePluginConfig(pluginID string, cfg map[string]any, mode registry.ValidateMode) []registry.FieldError {
	schema, err := h.manager.ParsedSchema(pluginID)
	if err != nil || schema == nil {
		// A plugin without a schema declares no contract to enforce.
		return nil
	}
	errs, warns := schema.Validate(cfg, mode)
	for _, w := range warns {
		h.log.Warn("plugin config carries a key its schema does not declare",
			"plugin_id", pluginID,
			"path", w.Path,
		)
	}
	return errs
}

// configValidationError writes the 422 body for a failed config validation. It
// stays shaped like every other API error, with a `details` array the app maps
// onto the fields it rendered.
func configValidationError(c *fiber.Ctx, fieldErrs []registry.FieldError) error {
	return c.Status(fiber.StatusUnprocessableEntity).JSON(configValidationBody(fieldErrs))
}

func configValidationBody(fieldErrs []registry.FieldError) fiber.Map {
	return fiber.Map{
		"data":    nil,
		"error":   "config validation failed",
		"details": fieldErrs,
	}
}

// deletePlugin stops and removes a plugin.
// DELETE /api/v1/plugins/:id
func (h *pluginsHandler) deletePlugin(c *fiber.Ctx) error {
	id := c.Params("id")
	if _, err := h.manager.GetByID(id); err != nil {
		return notFound(c, "plugin not found")
	}
	if err := h.manager.Remove(id); err != nil {
		return serverError(c, h.log, err)
	}
	h.hub.Broadcast("plugin_removed", fiber.Map{"id": id})
	return ok(c, fiber.Map{"deleted": true})
}

// restartPlugin restarts an installed plugin's sandbox.
// POST /api/v1/plugins/:id/restart
func (h *pluginsHandler) restartPlugin(c *fiber.Ctx) error {
	id := c.Params("id")

	h.log.Info("plugin restart requested",
		"plugin_id", id,
	)

	p, err := h.manager.Restart(id)
	if err != nil {
		if p == nil {
			h.log.Warn("plugin restart failed — not found",
				"plugin_id", id,
				"error", err,
			)
			return notFound(c, err.Error())
		}
		return serverError(c, h.log, err)
	}

	h.log.Info("plugin restart succeeded",
		"plugin_id", id,
	)
	h.hub.Broadcast("plugin_restarted", map[string]any{"plugin_id": id, "restart_count": 0})
	return ok(c, p)
}

// rollbackPlugin rolls back a plugin to its previous git commit.
// POST /api/v1/plugins/:id/rollback
func (h *pluginsHandler) rollbackPlugin(c *fiber.Ctx) error {
	id := c.Params("id")

	h.log.Info("plugin rollback requested",
		"plugin_id", id,
	)

	p, err := h.manager.Rollback(id)
	if err != nil {
		if p == nil {
			return notFound(c, err.Error())
		}
		return serverError(c, h.log, err)
	}

	h.hub.Broadcast("plugin_updated", p)
	return ok(c, p)
}

// disablePlugin stops a plugin's sandbox and marks it disabled so it is not
// restarted on hub boot.
// POST /api/v1/plugins/:id/disable
func (h *pluginsHandler) disablePlugin(c *fiber.Ctx) error {
	return h.setPluginEnabled(c, false)
}

// enablePlugin starts a disabled plugin's sandbox.
// POST /api/v1/plugins/:id/enable
func (h *pluginsHandler) enablePlugin(c *fiber.Ctx) error {
	return h.setPluginEnabled(c, true)
}

func (h *pluginsHandler) setPluginEnabled(c *fiber.Ctx, enabled bool) error {
	id := c.Params("id")
	h.log.Info("plugin set enabled requested",
		"plugin_id", id,
		"enabled", enabled,
	)

	p, err := h.manager.SetEnabled(id, enabled)
	if err != nil {
		if p == nil {
			return notFound(c, err.Error())
		}
		return serverError(c, h.log, err)
	}
	return ok(c, p)
}

// updatePlugin starts an asynchronous plugin update and returns immediately.
// The result is delivered over WebSocket as "plugin_updated" (success) or
// "plugin_update_failed" (failure). There is no version argument: an update
// moves the plugin to its repository's default-branch HEAD.
// PUT /api/v1/plugins/:id/update
func (h *pluginsHandler) updatePlugin(c *fiber.Ctx) error {
	// c.Params() points into the recycled request buffer; the update goroutine outlives it.
	id := strings.Clone(c.Params("id"))

	h.log.Info("plugin update requested",
		"plugin_id", id,
	)

	go func() {
		// Use a background context since the HTTP request may be gone by the
		// time the update completes (updates can take 30+ seconds).
		h.hub.Broadcast("plugin_log", map[string]string{
			"plugin_id": id,
			"level":     "info",
			"line":      "Update started — pulling latest version...",
		})
		p, err := h.manager.Update(id)
		if err != nil {
			h.log.Warn("plugin update failed",
				"plugin_id", id,
				"error", err,
			)
			h.hub.Broadcast("plugin_log", map[string]string{
				"plugin_id": id,
				"level":     "error",
				"line":      fmt.Sprintf("Update failed: %s", err.Error()),
			})
			h.hub.Broadcast("plugin_update_failed", map[string]string{
				"plugin_id": id,
				"error":     err.Error(),
			})
			return
		}
		h.hub.Broadcast("plugin_log", map[string]string{
			"plugin_id": id,
			"level":     "info",
			"line":      fmt.Sprintf("Update succeeded — version %s", p.Version),
		})
		h.hub.Broadcast("plugin_updated", p)
	}()

	return c.Status(fiber.StatusAccepted).JSON(fiber.Map{
		"status":    "accepted",
		"plugin_id": id,
	})
}

// getPluginConfigSchema returns config.schema.json for an installed plugin.
// GET /api/v1/plugins/:id/config-schema
func (h *pluginsHandler) getPluginConfigSchema(c *fiber.Ctx) error {
	id := c.Params("id")
	schema, err := h.manager.GetConfigSchema(id)
	if err != nil {
		if strings.Contains(err.Error(), "not found") {
			return notFound(c, err.Error())
		}
		if strings.Contains(err.Error(), "read config schema") {
			return notFound(c, "config.schema.json not found for plugin")
		}
		return serverError(c, h.log, err)
	}
	return ok(c, schema)
}

// getCatalog returns the plugin catalog — from the doimus-plugins curated registry with static fallback.
// GET /api/v1/plugins/catalog
func (h *pluginsHandler) getCatalog(c *fiber.Ctx) error {
	query := c.Query("q")
	var (
		entries []catalog.Entry
		err     error
	)
	if strings.TrimSpace(query) != "" {
		entries, err = h.catalog.Search(c.Context(), query)
	} else {
		entries, err = h.catalog.Get(c.Context())
	}
	if err != nil {
		return serverError(c, h.log, err)
	}
	return ok(c, entries)
}

// mjpegSnapshot returns the latest JPEG frame for a camera.
// GET /api/v1/plugins/:id/mjpeg/:camera/snapshot
func (h *pluginsHandler) mjpegSnapshot(c *fiber.Ctx) error {
	id := c.Params("id")
	cameraID := c.Params("camera")
	frame := h.manager.FrameStore.LatestFrame(id, cameraID)
	if frame == nil {
		return notFound(c, "no frame available")
	}
	c.Set("Content-Type", "image/jpeg")
	c.Set("Cache-Control", "no-cache")
	return c.Send(frame)
}

// deviceImage returns the latest stored image for a plugin device key.
// GET /api/v1/plugins/:id/image/:device/:key
func (h *pluginsHandler) deviceImage(c *fiber.Ctx) error {
	id := c.Params("id")
	deviceID := c.Params("device")
	key := c.Params("key")
	data, mime := h.manager.ImageStore.LatestImage(id, deviceID, key)
	if data == nil {
		// Don't cache 404s — the image may be stored later (S3/REST delay).
		// no-cache ensures the client re-validates on next request.
		c.Set("Cache-Control", "no-cache, must-revalidate")
		return notFound(c, "no image available")
	}
	c.Set("Content-Type", mime)
	c.Set("Cache-Control", "max-age=60")
	return c.Send(data)
}

// listDeviceImages returns metadata for all stored images for a device.
// GET /api/v1/plugins/:id/images/:device
func (h *pluginsHandler) listDeviceImages(c *fiber.Ctx) error {
	id := c.Params("id")
	deviceID := c.Params("device")
	entries := h.manager.ImageStore.ListImages(id, deviceID)
	if entries == nil {
		entries = []plugin.ImageHistoryEntry{}
	}
	return ok(c, entries)
}

// getDeviceImageHistory returns a specific image from the history by index.
// GET /api/v1/plugins/:id/images/:device/:index
func (h *pluginsHandler) getDeviceImageHistory(c *fiber.Ctx) error {
	id := c.Params("id")
	deviceID := c.Params("device")
	key := c.Query("key")
	if key == "" {
		return badRequest(c, "key query parameter is required")
	}
	index, err := c.ParamsInt("index")
	if err != nil || index < 0 {
		return badRequest(c, "invalid index")
	}
	data, mime, storedAt, ok := h.manager.ImageStore.GetImage(id, deviceID, key, index)
	if !ok {
		return notFound(c, "image not found")
	}
	c.Set("Content-Type", mime)
	c.Set("Cache-Control", "max-age=60")
	c.Set("X-Stored-At", storedAt.UTC().Format(time.RFC3339))
	return c.Send(data)
}

// deleteDeviceImages wipes all stored images for a device.
// DELETE /api/v1/plugins/:id/images/:device
func (h *pluginsHandler) deleteDeviceImages(c *fiber.Ctx) error {
	id := c.Params("id")
	deviceID := c.Params("device")
	h.manager.ImageStore.DeleteImages(id, deviceID)
	return ok(c, fiber.Map{"deleted": true})
}

// mjpegIdleTimeout is how long the hub waits for a new frame before it closes a
// viewer's MJPEG connection. Closing it unsubscribes the viewer and, when it was
// the last one, notifies the plugin to stop its relay — so this is the backstop
// that tears a stream (and a woken battery camera behind it) down when frames
// stop arriving, without waiting on a client to disconnect gracefully.
// A battery camera can need most of its wake window before the first frame
// reaches the hub (wake, relay allocation, ffmpeg startup). A shorter idle
// window makes the viewer disconnect and emit stream_idle just before that
// first frame, killing the relay it was waiting for.
const mjpegIdleTimeout = 30 * time.Second

// mjpegStream serves a multipart/x-mixed-replace MJPEG stream for a camera.
// GET /api/v1/plugins/:id/mjpeg/:camera
func (h *pluginsHandler) mjpegStream(c *fiber.Ctx) error {
	id := c.Params("id")
	cameraID := c.Params("camera")

	// Serve latest frame immediately if available.
	frame := h.manager.FrameStore.LatestFrame(id, cameraID)
	if frame == nil {
		return notFound(c, "no camera stream available")
	}

	c.Set("Content-Type", "multipart/x-mixed-replace; boundary=frame")
	c.Set("Cache-Control", "no-cache")
	c.Set("Connection", "keep-alive")

	// The response body is written on a goroutine that outlives this handler, and
	// fiber recycles its Ctx as soon as we return. Capture the request's Done
	// channel here, while it is still valid: reading c.Context() from inside the
	// writer below is a use-after-free that panics with a nil pointer dereference
	// and takes the whole hub down.
	reqDone := c.Context().Done()

	c.Context().SetBodyStreamWriter(func(w *bufio.Writer) {
		sub, latest, unsub := h.manager.FrameStore.Subscribe(id, cameraID)
		defer func() {
			unsub()
			// Last viewer gone: tell the plugin, so it can stop its relay rather
			// than stream into the void. This is the only reliable signal for a
			// client that vanished without sending a disconnect, and it closes
			// the camera down the moment the app stops watching instead of
			// waiting for a timeout.
			if h.manager.FrameStore.SubscriberCount(id, cameraID) == 0 {
				if err := h.manager.SendWebrtcCommandToPlugin(cameraID, map[string]any{"event": "stream_idle"}); err != nil {
					h.log.Debug("stream idle notify skipped",
						"plugin_id", id,
						"device_id", cameraID,
						"error", err,
					)
				}
			}
		}()

		writeFrame := func(frame []byte) {
			_, _ = fmt.Fprintf(w, "--frame\r\nContent-Type: image/jpeg\r\nContent-Length: %d\r\n\r\n", len(frame))
			_, _ = w.Write(frame)
			_, _ = fmt.Fprintf(w, "\r\n")
			_ = w.Flush()
		}

		if latest != nil {
			writeFrame(latest)
		}

		timer := time.NewTimer(mjpegIdleTimeout)
		defer timer.Stop()

		for {
			select {
			case frame := <-sub:
				writeFrame(frame)
				timer.Reset(mjpegIdleTimeout)
			case <-timer.C:
				return
			case <-reqDone:
				return
			}
		}
	})

	return nil
}

// getPluginLogs returns a plugin's persisted log lines, oldest first.
// GET /api/v1/plugins/:id/logs?limit=200
//
// The app also receives plugin_log live over the WebSocket; this endpoint is
// what makes the log readable after a restart, when the live buffer is gone.
func (h *pluginsHandler) getPluginLogs(c *fiber.Ctx) error {
	id := c.Params("id")
	if _, err := h.manager.GetByID(id); err != nil {
		return notFound(c, "plugin not found")
	}
	if h.store == nil {
		return ok(c, []registry.PluginLogRow{})
	}
	limit := c.QueryInt("limit", 200)
	rows, err := h.store.GetPluginLogs(id, limit)
	if err != nil {
		return serverError(c, h.log, err)
	}
	return ok(c, rows)
}

// getPluginHealth returns health diagnostics for a plugin.
// GET /api/v1/plugins/:id/health
func (h *pluginsHandler) getPluginHealth(c *fiber.Ctx) error {
	id := c.Params("id")
	p, err := h.manager.GetByID(id)
	if err != nil {
		return notFound(c, "plugin not found")
	}

	health := fiber.Map{
		"id":            p.ID,
		"status":        p.Status,
		"enabled":       p.Enabled,
		"version":       p.Version,
		"restart_count": p.RestartCount,
		"device_count":  p.DeviceCount,
		"error_message": p.ErrorMessage,
	}

	// Include uptime if the plugin is running.
	if p.Status == "running" && !p.LastStarted.IsZero() {
		health["uptime_seconds"] = time.Since(p.LastStarted).Seconds()
	}

	// Include the memory of the process running this plugin, once the runner has
	// reported a sample. One process runs one plugin, so the figure is this
	// plugin's own.
	if sample, found := h.manager.PluginMemory(p.ID); found {
		health["memory_rss_bytes"] = sample.RSS
		health["memory_heap_used_bytes"] = sample.HeapUsed
		health["memory_heap_total_bytes"] = sample.HeapTotal
		health["memory_external_bytes"] = sample.External
		health["memory_array_buffers_bytes"] = sample.ArrayBuffers
		health["host_plugins"] = []string{sample.Package}
	}

	// Per-plugin CPU, sampled by the liveness monitor (Linux only).
	if cpu, sampled := h.manager.PluginCPU(p.ID); sampled {
		health["cpu_percent"] = cpu
	}

	// Command delivery counters: how many forwarded commands the plugin
	// acknowledged or failed, and the most recent failure.
	if sent, failed, lastErr := h.manager.CommandStats(p.ID); sent > 0 {
		health["commands_sent"] = sent
		health["commands_failed"] = failed
		if lastErr != "" {
			health["last_command_error"] = lastErr
		}
	}

	return ok(c, health)
}

// pluginAction runs a plugin-defined action and returns its result.
// POST /api/v1/plugins/:id/action  {"action":"...","params":{...}}
//
// Actions are how the hub drives plugin-specific flows that are not device
// commands — the Tuya account link being the first: the plugin starts the link
// and hands back the QR payload, and a setup page polls it from here.
func (h *pluginsHandler) pluginAction(c *fiber.Ctx) error {
	id := c.Params("id")

	var req struct {
		Action string         `json:"action"`
		Params map[string]any `json:"params"`
	}
	if err := c.BodyParser(&req); err != nil || req.Action == "" {
		return badRequest(c, "action is required")
	}

	if _, err := h.manager.GetByID(id); err != nil {
		return notFound(c, "plugin not found")
	}

	result, err := h.manager.Action(id, req.Action, req.Params)
	if err != nil {
		return actionErrorResponse(c, h.log, err)
	}
	if len(result) == 0 {
		return ok(c, fiber.Map{})
	}
	return ok(c, fiber.Map{"result": json.RawMessage(result)})
}

// testPluginConfig runs the connection test a plugin declares in its manifest
// (`doimus.test_action`) against the config it currently holds.
// POST /api/v1/plugins/:id/config/test
//
// The action name stays server-side, so the client needs no knowledge of it. A
// plugin-reported failure is a normal outcome, not an HTTP error — the point is
// to show the user what the plugin saw — so it returns 200 with
// {"ok": false, "message": "..."}. Only a hub-side fault is an error status.
func (h *pluginsHandler) testPluginConfig(c *fiber.Ctx) error {
	id := c.Params("id")

	action, err := h.manager.TestAction(id)
	if err != nil {
		return notFound(c, "plugin not found")
	}
	if action == "" {
		return ok(c, fiber.Map{
			"ok":          false,
			"unsupported": true,
			"message":     "this plugin does not offer a connection test",
		})
	}

	raw, err := h.manager.Action(id, action, nil)
	if err != nil {
		var actionErr *plugin.ActionError
		if errors.As(err, &actionErr) {
			return ok(c, fiber.Map{"ok": false, "message": actionErr.Message})
		}
		if errors.Is(err, plugin.ErrActionTimeout) {
			return ok(c, fiber.Map{
				"ok":          false,
				"unsupported": true,
				"message":     "the plugin did not answer the test in time",
			})
		}
		return serverError(c, h.log, err)
	}

	result := parseTestResult(raw)
	h.log.Info("plugin config test",
		"plugin_id", id,
		"ok", result["ok"] == true,
	)
	return ok(c, result)
}

// parseTestResult normalises whatever the plugin returned into {ok, message}.
// A plugin that only echoes a string, or returns nothing, still counts as a
// pass: reaching here means the action ran without reporting an error.
func parseTestResult(raw json.RawMessage) fiber.Map {
	var structured struct {
		OK      *bool  `json:"ok"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(raw, &structured); err == nil && structured.OK != nil {
		out := fiber.Map{"ok": *structured.OK}
		if structured.Message != "" {
			out["message"] = structured.Message
		}
		return out
	}

	out := fiber.Map{"ok": true}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil && text != "" {
		out["message"] = text
	}
	return out
}
