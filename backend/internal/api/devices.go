package api

import (
	"encoding/csv"
	"log/slog"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/doimus/backend/internal/automation"
	"github.com/doimus/backend/internal/capability"
	"github.com/doimus/backend/internal/coerce"
	"github.com/doimus/backend/internal/entitlement"
	"github.com/doimus/backend/internal/plugin"
	"github.com/doimus/backend/internal/registry"
	"github.com/gofiber/fiber/v2"
)

// devicesHandler groups all device-related route handlers.
type devicesHandler struct {
	reg    *registry.Registry
	hub    *Hub
	engine *automation.Engine
	mgr    *plugin.Manager
	cs     *registry.Store
	ent    *entitlement.Store
	log    *slog.Logger
}

// accessoryLocked reports whether a device sits beyond the free accessory
// allowance and the hub is not unlocked. The entitlement store is nil in unit
// tests and standalone dev runs, which leaves the hub uncapped.
func (h *devicesHandler) accessoryLocked(device *registry.Device) bool {
	return h.ent != nil && entitlement.OverLimit(device) && !h.ent.Unlimited(time.Now())
}

// listDevices returns devices with optional room/search filtering and pagination.
// GET /api/v1/devices?limit=100&offset=0&room=Living+Room&q=search+term
func (h *devicesHandler) listDevices(c *fiber.Ctx) error {
	devices := h.reg.GetAll()
	if devices == nil {
		devices = []*registry.Device{}
	}

	// Optional room filter.
	if room := c.Query("room"); room != "" {
		filtered := make([]*registry.Device, 0, len(devices))
		for _, d := range devices {
			if d.Room == room {
				filtered = append(filtered, d)
			}
		}
		devices = filtered
	}

	// Optional search filter (matches name, type, or room).
	if q := c.Query("q"); q != "" {
		q = strings.ToLower(q)
		filtered := make([]*registry.Device, 0, len(devices))
		for _, d := range devices {
			if strings.Contains(strings.ToLower(d.Name), q) ||
				strings.Contains(strings.ToLower(string(d.Type)), q) ||
				strings.Contains(strings.ToLower(d.Room), q) {
				filtered = append(filtered, d)
			}
		}
		devices = filtered
	}

	devices = paginate(c, devices)

	return ok(c, devices)
}

// setDevicesState applies a state to multiple devices (bulk action).
// POST /api/v1/devices/bulk-set
// body: { "device_ids": ["id1", "id2"], "state": {"on": false} }
func (h *devicesHandler) setDevicesState(c *fiber.Ctx) error {
	var body struct {
		DeviceIDs []string       `json:"device_ids"`
		State     map[string]any `json:"state"`
	}
	if err := c.BodyParser(&body); err != nil {
		return badRequest(c, "invalid request body")
	}
	if len(body.DeviceIDs) == 0 {
		return badRequest(c, "device_ids is required")
	}
	if len(body.State) == 0 {
		return badRequest(c, "state is required")
	}

	devices := make([]*registry.Device, 0, len(body.DeviceIDs))
	for _, id := range body.DeviceIDs {
		device, err := h.reg.GetByID(id)
		if err != nil {
			continue
		}
		if h.accessoryLocked(device) {
			return accessoryLimited(c)
		}
		devices = append(devices, device)
	}

	updated := h.applyState(devices, body.State)
	return ok(c, fiber.Map{"updated": len(updated), "devices": updated})
}

// applyState merges the keys each device supports, updates its state, forwards
// the change to the owning plugin sandbox and broadcasts the result.
func (h *devicesHandler) applyState(devices []*registry.Device, state map[string]any) []*registry.Device {
	updated := make([]*registry.Device, 0, len(devices))
	for _, device := range devices {
		// Over-limit accessories are read-only; callers reject the request up
		// front, this keeps a forgotten path from actuating one silently.
		if h.accessoryLocked(device) {
			continue
		}
		filtered := supportedState(device, state)
		if len(filtered) == 0 {
			continue
		}
		result, err := h.reg.UpdateState(device.ID, filtered)
		if err != nil {
			continue
		}
		if h.mgr != nil {
			for key, value := range filtered {
				h.mgr.SetValueToDevice(device.ID, key, value)
			}
			h.mgr.BroadcastHubDeviceState(device.ID, filtered)
		}
		h.hub.Broadcast("device_updated", result)
		updated = append(updated, result)
	}
	return updated
}

// supportedState returns the subset of state whose keys are device capabilities.
func supportedState(device *registry.Device, state map[string]any) map[string]any {
	caps := make(map[string]struct{}, len(device.Capabilities))
	for _, c := range device.Capabilities {
		caps[c] = struct{}{}
	}
	filtered := make(map[string]any)
	for k, v := range state {
		if _, ok := caps[k]; ok {
			filtered[k] = v
		}
	}
	return filtered
}

// listRooms returns the known room names.
// GET /api/v1/rooms
func (h *devicesHandler) listRooms(c *fiber.Ctx) error {
	names, err := h.reg.ListRooms()
	if err != nil {
		return serverError(c, h.log, err)
	}
	return ok(c, names)
}

// createRoom creates an explicit room that persists even when empty.
// POST /api/v1/rooms
func (h *devicesHandler) createRoom(c *fiber.Ctx) error {
	var body struct {
		Name string `json:"name"`
	}
	if err := c.BodyParser(&body); err != nil {
		return badRequest(c, "invalid request body")
	}
	name := strings.TrimSpace(body.Name)
	if name == "" {
		return badRequest(c, "room name is required")
	}
	if len(name) > 128 {
		return badRequest(c, "room exceeds 128 characters")
	}

	created, err := h.reg.CreateRoom(name)
	if err != nil {
		return serverError(c, h.log, err)
	}
	return ok(c, fiber.Map{"name": created})
}

// renameRoom renames a room and moves every device assigned to it.
// PATCH /api/v1/rooms/:name
func (h *devicesHandler) renameRoom(c *fiber.Ctx) error {
	oldName := strings.TrimSpace(c.Params("name"))
	if oldName == "" {
		return badRequest(c, "room is required")
	}

	var body struct {
		Name string `json:"name"`
	}
	if err := c.BodyParser(&body); err != nil {
		return badRequest(c, "invalid request body")
	}
	newName := strings.TrimSpace(body.Name)
	if newName == "" {
		return badRequest(c, "room name is required")
	}
	if len(newName) > 128 {
		return badRequest(c, "room exceeds 128 characters")
	}

	affected, err := h.reg.RenameRoom(oldName, newName)
	if err != nil {
		return serverError(c, h.log, err)
	}
	for _, d := range affected {
		h.hub.Broadcast("device_updated", d.SyncJSON())
	}
	return ok(c, fiber.Map{"room": newName, "devices": len(affected)})
}

// deleteRoom deletes a room and unassigns every device in it.
// DELETE /api/v1/rooms/:name
func (h *devicesHandler) deleteRoom(c *fiber.Ctx) error {
	name := strings.TrimSpace(c.Params("name"))
	if name == "" {
		return badRequest(c, "room is required")
	}

	affected, err := h.reg.DeleteRoom(name)
	if err != nil {
		return serverError(c, h.log, err)
	}
	for _, d := range affected {
		h.hub.Broadcast("device_updated", d.SyncJSON())
	}
	return ok(c, fiber.Map{"deleted": true, "devices": len(affected)})
}

// setRoomState applies a state to all devices in a room.
// POST /api/v1/rooms/:name/set
func (h *devicesHandler) setRoomState(c *fiber.Ctx) error {
	room := c.Params("name")
	if room == "" {
		return badRequest(c, "room is required")
	}

	var newState map[string]any
	if err := c.BodyParser(&newState); err != nil {
		return badRequest(c, "invalid request body")
	}

	devices := make([]*registry.Device, 0)
	for _, d := range h.reg.GetAll() {
		if d.Room == room {
			devices = append(devices, d)
		}
	}

	for _, d := range devices {
		if h.accessoryLocked(d) {
			return accessoryLimited(c)
		}
	}

	updated := h.applyState(devices, newState)
	return ok(c, fiber.Map{"updated": len(updated), "devices": updated})
}

// getDevice returns a single device by ID.
// GET /api/v1/devices/:id
func (h *devicesHandler) getDevice(c *fiber.Ctx) error {
	id := c.Params("id")
	d, err := h.reg.GetByID(id)
	if err != nil {
		return notFound(c, "device not found")
	}
	return ok(c, d)
}

// getDeviceMonthlyEnergy returns monthly kWh totals for a device.
// GET /api/v1/devices/:id/energy/monthly
func (h *devicesHandler) getDeviceMonthlyEnergy(c *fiber.Ctx) error {
	id := c.Params("id")
	entries, err := h.reg.GetMonthlyEnergy(id)
	if err != nil {
		return notFound(c, "device not found")
	}
	h.applyTariff(id, entries)
	return ok(c, entries)
}

// getDeviceDailyEnergy returns per-day kWh totals for a device within a month.
// GET /api/v1/devices/:id/energy/daily?year=2026&month=8 (defaults to current month)
func (h *devicesHandler) getDeviceDailyEnergy(c *fiber.Ctx) error {
	id := c.Params("id")
	now := time.Now()
	year, month := now.Year(), int(now.Month())
	if y, err := strconv.Atoi(c.Query("year")); err == nil && y > 0 {
		year = y
	}
	if m, err := strconv.Atoi(c.Query("month")); err == nil && m >= 1 && m <= 12 {
		month = m
	}
	entries, err := h.reg.GetDailyEnergy(id, year, month)
	if err != nil {
		return notFound(c, "device not found")
	}
	h.applyDailyTariff(id, entries)
	return ok(c, entries)
}

// applyTariff multiplies each month's kWh by the device's effective price and
// fills the cost field. When no tariff is configured the cost is omitted.
func (h *devicesHandler) applyTariff(deviceID string, entries []registry.MonthlyEnergy) {
	price := h.effectivePrice(deviceID)
	if !usablePrice(price) {
		return
	}
	for i := range entries {
		entries[i].Cost = round2(entries[i].KWh * price)
	}
}

// applyDailyTariff multiplies each day's kWh by the device's effective price
// and fills the cost field. When no tariff is configured the cost is omitted.
func (h *devicesHandler) applyDailyTariff(deviceID string, entries []registry.DailyEnergy) {
	price := h.effectivePrice(deviceID)
	if !usablePrice(price) {
		return
	}
	for i := range entries {
		entries[i].Cost = round2(entries[i].KWh * price)
	}
}

// effectivePrice prefers the all-in price published by the device (e.g. an
// electricity supplier's bill-derived €/kWh) over the hub-wide fallback.
func (h *devicesHandler) effectivePrice(deviceID string) float64 {
	device, err := h.reg.GetByID(deviceID)
	if err == nil && device != nil {
		if price, ok := coerce.Float(device.State["tariff_price_per_kwh"]); ok && usablePrice(price) {
			return price
		}
	}
	return h.energyPrice()
}

// energyPrice returns the configured hub-wide price per kWh, or 0 when unset.
func (h *devicesHandler) energyPrice() float64 {
	if h.cs == nil {
		return 0
	}
	priceRaw, err := h.cs.GetEncryptedConfig(configKeyEnergyPrice)
	if err != nil || priceRaw == "" {
		return 0
	}
	price, err := strconv.ParseFloat(priceRaw, 64)
	if err != nil {
		return 0
	}
	return price
}

func usablePrice(price float64) bool {
	return price > 0 && !math.IsNaN(price) && !math.IsInf(price, 0)
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}

// getDeviceSamples returns the last 24h consumption samples for a device.
// GET /api/v1/devices/:id/samples
func (h *devicesHandler) getDeviceSamples(c *fiber.Ctx) error {
	id := c.Params("id")
	samples, err := h.reg.GetSamples(id)
	if err != nil {
		return notFound(c, "device not found")
	}
	return ok(c, samples)
}

// getDeviceSamplesCSV exports the last 24h consumption samples as CSV.
// GET /api/v1/devices/:id/samples.csv
func (h *devicesHandler) getDeviceSamplesCSV(c *fiber.Ctx) error {
	id := c.Params("id")
	samples, err := h.reg.GetSamples(id)
	if err != nil {
		return notFound(c, "device not found")
	}
	num := func(v *float64) string {
		if v == nil {
			return ""
		}
		return strconv.FormatFloat(*v, 'f', -1, 64)
	}
	var b strings.Builder
	w := csv.NewWriter(&b)
	_ = w.Write([]string{"sampled_at", "power", "current", "voltage", "energy", "temperature", "humidity"})
	for _, s := range samples {
		_ = w.Write([]string{
			s.SampledAt, num(s.Power), num(s.Current), num(s.Voltage),
			num(s.Energy), num(s.Temperature), num(s.Humidity),
		})
	}
	w.Flush()

	var safeID strings.Builder
	for _, r := range id {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			safeID.WriteRune(r)
		} else {
			safeID.WriteByte('_')
		}
	}
	c.Set(fiber.HeaderContentType, "text/csv; charset=utf-8")
	c.Set(fiber.HeaderContentDisposition, `attachment; filename="`+safeID.String()+`-samples.csv"`)
	return c.SendString(b.String())
}

// getDeviceRollups returns hourly aggregates for one device metric.
// GET /api/v1/devices/:id/rollups?metric=temperature&hours=168
func (h *devicesHandler) getDeviceRollups(c *fiber.Ctx) error {
	id := c.Params("id")
	metric := c.Query("metric", "power")
	if !registry.ValidRollupMetric(metric) {
		return badRequest(c, "unknown metric; valid: "+strings.Join(registry.RollupMetrics, ", "))
	}
	hours := 168
	if v, err := strconv.Atoi(c.Query("hours")); err == nil && v > 0 && v <= 24*90 {
		hours = v
	}
	points, err := h.reg.GetRollups(id, metric, time.Now().Add(-time.Duration(hours)*time.Hour))
	if err != nil {
		return notFound(c, "device not found")
	}
	return ok(c, fiber.Map{"metric": metric, "hours": hours, "points": points})
}

// getDeviceTimeline returns the last 24h timeline for a device.
// GET /api/v1/devices/:id/timeline
func (h *devicesHandler) getDeviceTimeline(c *fiber.Ctx) error {
	id := c.Params("id")
	entries, err := h.reg.GetTimeline(id)
	if err != nil {
		return notFound(c, "device not found")
	}
	return ok(c, entries)
}

// setDeviceState merges the request body into the device state.
// POST /api/v1/devices/:id/set
func (h *devicesHandler) setDeviceState(c *fiber.Ctx) error {
	id := c.Params("id")

	device, err := h.reg.GetByID(id)
	if err != nil {
		return notFound(c, "device not found")
	}
	if h.accessoryLocked(device) {
		return accessoryLimited(c)
	}

	var newState map[string]any
	if err := c.BodyParser(&newState); err != nil {
		return badRequest(c, "invalid request body")
	}

	// Validate all keys are known capabilities.
	capsSet := make(map[string]struct{}, len(device.Capabilities))
	for _, cap := range device.Capabilities {
		capsSet[cap] = struct{}{}
	}
	for key, value := range newState {
		if _, ok := capsSet[key]; !ok {
			return badRequest(c, "unknown state key: "+key)
		}
		if err := capability.Validate(key, value); err != nil {
			return badRequest(c, err.Error())
		}
	}

	updated, err := h.reg.UpdateState(id, newState)
	if err != nil {
		return notFound(c, "device not found")
	}

	// Forward state change to the plugin sandbox (fire-and-forget).
	if h.mgr != nil {
		for key, value := range newState {
			h.mgr.SetValueToDevice(id, key, value)
		}
		h.mgr.BroadcastHubDeviceState(id, newState)
	}

	h.hub.Broadcast("device_updated", updated)
	return ok(c, updated)
}

// updateDeviceMeta updates device name and/or room.
// PATCH /api/v1/devices/:id
func (h *devicesHandler) updateDeviceMeta(c *fiber.Ctx) error {
	id := c.Params("id")

	d, err := h.reg.GetByID(id)
	if err != nil {
		return notFound(c, "device not found")
	}

	var body struct {
		Name *string `json:"name"`
		Room *string `json:"room"`
	}
	if err := c.BodyParser(&body); err != nil {
		return badRequest(c, "invalid request body")
	}

	if body.Name != nil {
		if len(*body.Name) > 128 {
			return badRequest(c, "name exceeds 128 characters")
		}
		d.Name = *body.Name
		if err := h.reg.Save(d); err != nil {
			return serverError(c, h.log, err)
		}
	}

	if body.Room != nil {
		if len(*body.Room) > 128 {
			return badRequest(c, "room exceeds 128 characters")
		}
		updated, err := h.reg.AssignRoom(id, *body.Room)
		if err != nil {
			return serverError(c, h.log, err)
		}
		d = updated
	}

	h.hub.Broadcast("device_updated", d)
	return ok(c, d)
}

// updateDeviceMetadata updates device metadata key-value pairs.
// PATCH /api/v1/devices/:id/metadata
func (h *devicesHandler) updateDeviceMetadata(c *fiber.Ctx) error {
	id := c.Params("id")

	var meta map[string]any
	if err := c.BodyParser(&meta); err != nil {
		return badRequest(c, "invalid request body")
	}

	for k, v := range meta {
		if plugin.IsHubOwnedMetadataKey(k) {
			return badRequest(c, "metadata key is managed by the hub: "+k)
		}
		if plugin.IsPluginOwnedMetadataKey(k) || plugin.IsMetadataNoiseKey(k) {
			return badRequest(c, "metadata key is managed by plugins: "+k)
		}
		// The hub compares hidden with a Go bool (weather / presence services),
		// so accepting "true" as a string would silently break those gates.
		if k == "hidden" && v != nil {
			if _, ok := v.(bool); !ok {
				return badRequest(c, "metadata.hidden must be a boolean")
			}
		}
	}

	device, err := h.reg.UpdateMetadata(id, func(current map[string]any) {
		for k, v := range meta {
			if v == nil {
				delete(current, k)
			} else {
				current[k] = v
			}
		}
	})
	if err != nil {
		return notFound(c, "device not found")
	}

	h.hub.Broadcast("device_updated", device)
	return ok(c, device.Metadata)
}

// wipeDeviceActivity deletes all timeline entries for a single device.
// DELETE /api/v1/devices/:id/activity
func (h *devicesHandler) wipeDeviceActivity(c *fiber.Ctx) error {
	id := c.Params("id")
	if err := h.reg.WipeDeviceActivity(id); err != nil {
		return notFound(c, "device not found")
	}
	return ok(c, fiber.Map{"deleted": true})
}

// wipeAllActivity deletes ALL timeline entries across all devices.
// DELETE /api/v1/activity
func (h *devicesHandler) wipeAllActivity(c *fiber.Ctx) error {
	if err := h.reg.WipeAllActivity(); err != nil {
		return serverError(c, h.log, err)
	}
	return ok(c, fiber.Map{"deleted": true})
}

// deleteDevice removes a device from the registry.
// DELETE /api/v1/devices/:id
func (h *devicesHandler) deleteDevice(c *fiber.Ctx) error {
	id := c.Params("id")
	d, err := h.reg.GetByID(id)
	if err != nil {
		return notFound(c, "device not found")
	}
	if d.PluginID != "" {
		msg := "device is managed by a plugin; remove the plugin instead"
		return c.Status(fiber.StatusConflict).JSON(apiResponse{Error: &msg})
	}
	if err := h.reg.Delete(id); err != nil {
		return notFound(c, "device not found")
	}
	// Prune in-memory automation rules that referenced this device.
	if h.engine != nil {
		h.engine.PruneByDeviceID(id)
	}
	h.hub.Broadcast("device_removed", fiber.Map{"id": id})
	return ok(c, fiber.Map{"deleted": true})
}
