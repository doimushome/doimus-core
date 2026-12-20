package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/doimus/backend/config"
	"github.com/doimus/backend/internal/registry"
	"github.com/gofiber/fiber/v2"
	_ "github.com/mattn/go-sqlite3"
)

// ─── test helpers ─────────────────────────────────────────────────────────────

// newTestRegistry builds an in-memory registry (SQLite ":memory:").
func newTestRegistry(t *testing.T) *registry.Registry {
	t.Helper()
	store, err := registry.NewStore(":memory:", "")
	if err != nil {
		t.Fatalf("registry.NewStore: %v", err)
	}
	reg, err := registry.NewRegistry(store)
	if err != nil {
		t.Fatalf("registry.NewRegistry: %v", err)
	}
	return reg
}

// newTestHub returns a Hub backed by a nop logger.
func newTestHub(t *testing.T) *Hub {
	t.Helper()
	return NewHub(slog.New(slog.DiscardHandler))
}

// deviceApp builds a minimal Fiber app that mounts the devices handler
// WITHOUT JWT middleware, so tests do not need tokens.
func deviceApp(reg *registry.Registry, hub *Hub) *fiber.App {
	app := fiber.New(fiber.Config{ErrorHandler: func(c *fiber.Ctx, err error) error {
		code := fiber.StatusInternalServerError
		if e, ok := err.(*fiber.Error); ok {
			code = e.Code
		}
		msg := err.Error()
		return c.Status(code).JSON(apiResponse{Error: &msg})
	}})

	dh := &devicesHandler{reg: reg, hub: hub}
	app.Get("/devices", dh.listDevices)
	app.Get("/devices/:id", dh.getDevice)
	app.Get("/devices/:id/timeline", dh.getDeviceTimeline)
	app.Post("/devices/:id/set", dh.setDeviceState)
	app.Patch("/devices/:id", dh.updateDeviceMeta)
	app.Patch("/devices/:id/metadata", dh.updateDeviceMetadata)
	app.Delete("/devices/:id", dh.deleteDevice)
	app.Get("/rooms", dh.listRooms)
	app.Post("/rooms", dh.createRoom)
	app.Patch("/rooms/:name", dh.renameRoom)
	app.Delete("/rooms/:name", dh.deleteRoom)
	return app
}

// doRequest is a thin httptest helper.
func doRequest(t *testing.T, app *fiber.App, method, path string, body any) *http.Response {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		r = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, r)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := app.Test(req, -1)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	return resp
}

// decodeBody reads the response body and decodes the top-level apiResponse.
func decodeBody(t *testing.T, resp *http.Response) map[string]any {
	t.Helper()
	defer resp.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode response body: %v", err)
	}
	return out
}

// seedDevice saves a device into the registry and returns it.
func seedDevice(t *testing.T, reg *registry.Registry, id, name, room string) *registry.Device {
	t.Helper()
	d := &registry.Device{
		ID:           id,
		Name:         name,
		Type:         registry.TypeLight,
		Room:         room,
		PluginID:     "test-plugin",
		State:        map[string]any{"on": false, "brightness": 50},
		Capabilities: []string{"on", "brightness"},
		CreatedAt:    time.Now(),
		UpdatedAt:    time.Now(),
	}
	if err := reg.Save(d); err != nil {
		t.Fatalf("seed device %q: %v", id, err)
	}
	return d
}

// seedDeviceNoPlugin saves a device with no owning plugin.
func seedDeviceNoPlugin(t *testing.T, reg *registry.Registry, id, name, room string) *registry.Device {
	t.Helper()
	d := &registry.Device{
		ID:           id,
		Name:         name,
		Type:         registry.TypeLight,
		Room:         room,
		PluginID:     "",
		State:        map[string]any{"on": false},
		Capabilities: []string{"on"},
		CreatedAt:    time.Now(),
		UpdatedAt:    time.Now(),
	}
	if err := reg.Save(d); err != nil {
		t.Fatalf("seed device %q: %v", id, err)
	}
	return d
}

// ─── GET /devices ─────────────────────────────────────────────────────────────

func TestListDevices_Empty(t *testing.T) {
	reg := newTestRegistry(t)
	app := deviceApp(reg, newTestHub(t))

	resp := doRequest(t, app, http.MethodGet, "/devices", nil)
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status: got %d want 200", resp.StatusCode)
	}

	body := decodeBody(t, resp)
	data, ok := body["data"].([]any)
	if !ok {
		t.Fatalf("expected data to be an array, got %T", body["data"])
	}
	if len(data) != 0 {
		t.Errorf("expected empty array, got %d devices", len(data))
	}
}

func TestListDevices_GroupedByRoom(t *testing.T) {
	reg := newTestRegistry(t)
	hub := newTestHub(t)
	seedDevice(t, reg, "d1", "Lamp", "Living Room")
	seedDevice(t, reg, "d2", "Ceiling", "Living Room")
	seedDevice(t, reg, "d3", "Bed Lamp", "Bedroom")

	app := deviceApp(reg, hub)
	resp := doRequest(t, app, http.MethodGet, "/devices", nil)

	if resp.StatusCode != http.StatusOK {
		t.Errorf("status: got %d want 200", resp.StatusCode)
	}

	body := decodeBody(t, resp)
	data, ok := body["data"].([]any)
	if !ok {
		t.Fatalf("expected data array, got %T", body["data"])
	}
	if len(data) != 3 {
		t.Fatalf("expected 3 devices, got %d", len(data))
	}
}

func TestListDevices_Uncategorised(t *testing.T) {
	reg := newTestRegistry(t)
	hub := newTestHub(t)
	seedDevice(t, reg, "d1", "Lamp", "") // empty room

	app := deviceApp(reg, hub)
	resp := doRequest(t, app, http.MethodGet, "/devices", nil)

	body := decodeBody(t, resp)
	data, ok := body["data"].([]any)
	if !ok {
		t.Fatalf("expected data to be an array, got %T", body["data"])
	}
	if len(data) != 1 {
		t.Fatalf("expected 1 device, got %d", len(data))
	}
	dev := data[0].(map[string]any)
	if dev["room"] != "" {
		t.Errorf("expected empty room, got %v", dev["room"])
	}
}

// ─── GET /devices/:id ─────────────────────────────────────────────────────────

func TestGetDevice_Found(t *testing.T) {
	reg := newTestRegistry(t)
	hub := newTestHub(t)
	seedDevice(t, reg, "dev-abc", "My Light", "Kitchen")

	app := deviceApp(reg, hub)
	resp := doRequest(t, app, http.MethodGet, "/devices/dev-abc", nil)

	if resp.StatusCode != http.StatusOK {
		t.Errorf("status: got %d want 200", resp.StatusCode)
	}
	body := decodeBody(t, resp)
	data := body["data"].(map[string]any)
	if data["id"] != "dev-abc" {
		t.Errorf("id: got %v want dev-abc", data["id"])
	}
	if data["name"] != "My Light" {
		t.Errorf("name: got %v want My Light", data["name"])
	}
}

func TestGetDevice_ExposesExtraFields(t *testing.T) {
	reg := newTestRegistry(t)
	hub := newTestHub(t)
	d := seedDevice(t, reg, "dev-extra", "Meter", "Utility")
	d.Extra = map[string]any{
		"consumptions": []any{1.5, 2.1},
		"voltage":      230,
	}
	if err := reg.Save(d); err != nil {
		t.Fatalf("save device with extra fields: %v", err)
	}

	app := deviceApp(reg, hub)
	resp := doRequest(t, app, http.MethodGet, "/devices/dev-extra", nil)

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: got %d want 200", resp.StatusCode)
	}
	body := decodeBody(t, resp)
	data := body["data"].(map[string]any)
	if data["voltage"] != float64(230) {
		t.Fatalf("voltage: got %v want 230", data["voltage"])
	}
	if _, ok := data["consumptions"].([]any); !ok {
		t.Fatalf("consumptions: got %T want []any", data["consumptions"])
	}
}

func TestGetDevice_NotFound(t *testing.T) {
	reg := newTestRegistry(t)
	app := deviceApp(reg, newTestHub(t))

	resp := doRequest(t, app, http.MethodGet, "/devices/ghost", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("status: got %d want 404", resp.StatusCode)
	}
}

func TestGetDeviceTimeline_OK(t *testing.T) {
	reg := newTestRegistry(t)
	hub := newTestHub(t)
	d := &registry.Device{
		ID:           "sensor-1",
		Name:         "Door Sensor",
		Type:         registry.TypeSensor,
		Room:         "Hall",
		PluginID:     "test-plugin",
		State:        map[string]any{"contact": false, "temperature": 20.0},
		Capabilities: []string{"contact", "temperature"},
		CreatedAt:    time.Now().Add(-30 * time.Second),
		UpdatedAt:    time.Now().Add(-30 * time.Second),
	}
	if err := reg.Save(d); err != nil {
		t.Fatalf("seed sensor: %v", err)
	}
	if _, err := reg.UpdateState("sensor-1", map[string]any{"contact": true}); err != nil {
		t.Fatalf("UpdateState contact: %v", err)
	}
	if _, err := reg.UpdateState("sensor-1", map[string]any{"temperature": 20.9}); err != nil {
		t.Fatalf("UpdateState temp small delta: %v", err)
	}
	if _, err := reg.UpdateState("sensor-1", map[string]any{"temperature": 22.6}); err != nil {
		t.Fatalf("UpdateState temp large delta: %v", err)
	}

	app := deviceApp(reg, hub)
	resp := doRequest(t, app, http.MethodGet, "/devices/sensor-1/timeline", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: got %d want 200", resp.StatusCode)
	}

	body := decodeBody(t, resp)
	data, ok := body["data"].([]any)
	if !ok {
		t.Fatalf("expected timeline array, got %T", body["data"])
	}
	if len(data) != 2 {
		t.Fatalf("expected 2 timeline entries, got %d", len(data))
	}

	first := data[0].(map[string]any)
	second := data[1].(map[string]any)
	if first["event_type"] != string(registry.TimelineEventBoolChanged) {
		t.Errorf("first event_type: got %v want %q", first["event_type"], registry.TimelineEventBoolChanged)
	}
	if first["state_key"] != "contact" {
		t.Errorf("first state_key: got %v want contact", first["state_key"])
	}
	if second["event_type"] != string(registry.TimelineEventMajorTempChange) {
		t.Errorf("second event_type: got %v want %q", second["event_type"], registry.TimelineEventMajorTempChange)
	}
	if second["state_key"] != "temperature" {
		t.Errorf("second state_key: got %v want temperature", second["state_key"])
	}
}

func TestGetDeviceTimeline_NotFound(t *testing.T) {
	reg := newTestRegistry(t)
	app := deviceApp(reg, newTestHub(t))
	resp := doRequest(t, app, http.MethodGet, "/devices/missing/timeline", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("status: got %d want 404", resp.StatusCode)
	}
}

// ─── POST /devices/:id/set ────────────────────────────────────────────────────

func TestSetDeviceState_OK(t *testing.T) {
	reg := newTestRegistry(t)
	hub := newTestHub(t)
	seedDevice(t, reg, "dev-light", "Bulb", "Hall")

	app := deviceApp(reg, hub)
	resp := doRequest(t, app, http.MethodPost, "/devices/dev-light/set",
		map[string]any{"on": true, "brightness": 90})

	if resp.StatusCode != http.StatusOK {
		t.Errorf("status: got %d want 200", resp.StatusCode)
	}
	body := decodeBody(t, resp)
	data := body["data"].(map[string]any)
	state := data["state"].(map[string]any)
	if state["on"] != true {
		t.Errorf("state.on: got %v want true", state["on"])
	}
}

func TestSetDeviceState_NotFound(t *testing.T) {
	reg := newTestRegistry(t)
	app := deviceApp(reg, newTestHub(t))

	resp := doRequest(t, app, http.MethodPost, "/devices/ghost/set",
		map[string]any{"on": true})
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("status: got %d want 404", resp.StatusCode)
	}
}

func TestSetDeviceState_InvalidBody(t *testing.T) {
	reg := newTestRegistry(t)
	hub := newTestHub(t)
	seedDevice(t, reg, "dev-x", "X", "Room")

	app := deviceApp(reg, hub)
	req := httptest.NewRequest(http.MethodPost, "/devices/dev-x/set", bytes.NewBufferString("not-json"))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req, -1)
	if err != nil {
		t.Fatalf("app.Test: %v", err)
	}
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status: got %d want 400", resp.StatusCode)
	}
}

// ─── PATCH /devices/:id ───────────────────────────────────────────────────────

func TestUpdateDeviceMeta_Name(t *testing.T) {
	reg := newTestRegistry(t)
	hub := newTestHub(t)
	seedDevice(t, reg, "dev-meta", "Old Name", "Office")

	app := deviceApp(reg, hub)
	resp := doRequest(t, app, http.MethodPatch, "/devices/dev-meta",
		map[string]any{"name": "New Name"})

	if resp.StatusCode != http.StatusOK {
		t.Errorf("status: got %d want 200", resp.StatusCode)
	}
	body := decodeBody(t, resp)
	data := body["data"].(map[string]any)
	if data["name"] != "New Name" {
		t.Errorf("name: got %v want New Name", data["name"])
	}
}

func TestUpdateDeviceMeta_Room(t *testing.T) {
	reg := newTestRegistry(t)
	hub := newTestHub(t)
	seedDevice(t, reg, "dev-room", "Lamp", "Old Room")

	app := deviceApp(reg, hub)
	resp := doRequest(t, app, http.MethodPatch, "/devices/dev-room",
		map[string]any{"room": "New Room"})

	if resp.StatusCode != http.StatusOK {
		t.Errorf("status: got %d want 200", resp.StatusCode)
	}
	body := decodeBody(t, resp)
	data := body["data"].(map[string]any)
	if data["room"] != "New Room" {
		t.Errorf("room: got %v want New Room", data["room"])
	}
}

func TestUpdateDeviceMeta_NotFound(t *testing.T) {
	reg := newTestRegistry(t)
	app := deviceApp(reg, newTestHub(t))

	resp := doRequest(t, app, http.MethodPatch, "/devices/ghost",
		map[string]any{"name": "X"})
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("status: got %d want 404", resp.StatusCode)
	}
}

// ─── DELETE /devices/:id ──────────────────────────────────────────────────────

func TestDeleteDevice_OK(t *testing.T) {
	reg := newTestRegistry(t)
	hub := newTestHub(t)
	seedDeviceNoPlugin(t, reg, "dev-del", "To Delete", "Room")

	app := deviceApp(reg, hub)
	resp := doRequest(t, app, http.MethodDelete, "/devices/dev-del", nil)

	if resp.StatusCode != http.StatusOK {
		t.Errorf("status: got %d want 200", resp.StatusCode)
	}
	body := decodeBody(t, resp)
	data := body["data"].(map[string]any)
	if data["deleted"] != true {
		t.Errorf("deleted flag: got %v want true", data["deleted"])
	}

	// Confirm it is gone.
	resp2 := doRequest(t, app, http.MethodGet, "/devices/dev-del", nil)
	if resp2.StatusCode != http.StatusNotFound {
		t.Errorf("after delete GET status: got %d want 404", resp2.StatusCode)
	}
}

func TestDeleteDevice_NotFound(t *testing.T) {
	reg := newTestRegistry(t)
	app := deviceApp(reg, newTestHub(t))

	resp := doRequest(t, app, http.MethodDelete, "/devices/ghost", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("status: got %d want 404", resp.StatusCode)
	}
}

func TestDeleteDevice_PluginOwned(t *testing.T) {
	reg := newTestRegistry(t)
	seedDevice(t, reg, "dev-plugin", "Plugin Device", "Room") // has PluginID set

	app := deviceApp(reg, newTestHub(t))
	resp := doRequest(t, app, http.MethodDelete, "/devices/dev-plugin", nil)
	if resp.StatusCode != http.StatusConflict {
		t.Errorf("status: got %d want 409", resp.StatusCode)
	}
}

// TestDeleteDevice_AlreadyDeleted verifies that deleting a device that no longer
// exists returns 404 on the second attempt (QA-NEW-18).
func TestDeleteDevice_AlreadyDeleted(t *testing.T) {
	reg := newTestRegistry(t)
	hub := newTestHub(t)
	seedDeviceNoPlugin(t, reg, "dev-double-del", "Gone Soon", "Room")

	app := deviceApp(reg, hub)

	// First delete: must succeed with 200.
	resp1 := doRequest(t, app, http.MethodDelete, "/devices/dev-double-del", nil)
	if resp1.StatusCode != http.StatusOK {
		t.Fatalf("first delete: got %d want 200", resp1.StatusCode)
	}

	// Second delete: device is already gone — must return 404.
	resp2 := doRequest(t, app, http.MethodDelete, "/devices/dev-double-del", nil)
	if resp2.StatusCode != http.StatusNotFound {
		t.Errorf("second delete: got %d want 404", resp2.StatusCode)
	}
}

// ─── QA-NEW-14: setDeviceState with unknown capability key ───────────────────

// TestSetDeviceState_UnknownKey verifies that PATCHing state with a key that
// is not in the device's Capabilities list returns HTTP 400 (QA-NEW-14, BE-07).
func TestSetDeviceState_UnknownKey(t *testing.T) {
	reg := newTestRegistry(t)
	hub := newTestHub(t)

	// Seed a device whose only capability is "on" — no "brightness".
	d := &registry.Device{
		ID:           "dev-caps-only",
		Name:         "Single Cap",
		Type:         registry.TypeLight,
		Room:         "Room",
		PluginID:     "test-plugin",
		State:        map[string]any{"on": false},
		Capabilities: []string{"on"},
		CreatedAt:    time.Now(),
		UpdatedAt:    time.Now(),
	}
	if err := reg.Save(d); err != nil {
		t.Fatalf("seed device: %v", err)
	}

	app := deviceApp(reg, hub)

	// Attempt to set "brightness" which is not in Capabilities — must return 400.
	resp := doRequest(t, app, http.MethodPost, "/devices/dev-caps-only/set",
		map[string]any{"brightness": 50})

	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status: got %d want 400 for unknown capability key", resp.StatusCode)
	}
	body := decodeBody(t, resp)
	if body["error"] == nil {
		t.Error("expected non-nil error field when setting unknown capability key")
	}
}

// ─── QA-NEW-15: updateDeviceMeta name length boundary ────────────────────────

// TestUpdateDeviceMeta_NameTooLong verifies that a name of 129 characters is
// rejected with HTTP 400 (QA-NEW-15, BE-08).
func TestUpdateDeviceMeta_NameTooLong(t *testing.T) {
	reg := newTestRegistry(t)
	hub := newTestHub(t)
	seedDevice(t, reg, "dev-namelen", "Original", "Room")

	app := deviceApp(reg, hub)

	longName := strings.Repeat("a", 129)
	resp := doRequest(t, app, http.MethodPatch, "/devices/dev-namelen",
		map[string]any{"name": longName})

	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status: got %d want 400 for 129-char name", resp.StatusCode)
	}
}

// TestUpdateDeviceMeta_NameBoundary verifies that a name of exactly 128
// characters is accepted with HTTP 200 (QA-NEW-15).
func TestUpdateDeviceMeta_NameBoundary(t *testing.T) {
	reg := newTestRegistry(t)
	hub := newTestHub(t)
	seedDevice(t, reg, "dev-nameboundary", "Original", "Room")

	app := deviceApp(reg, hub)

	exactName := strings.Repeat("b", 128)
	resp := doRequest(t, app, http.MethodPatch, "/devices/dev-nameboundary",
		map[string]any{"name": exactName})

	if resp.StatusCode != http.StatusOK {
		t.Errorf("status: got %d want 200 for 128-char name", resp.StatusCode)
	}
	body := decodeBody(t, resp)
	data := body["data"].(map[string]any)
	if data["name"] != exactName {
		t.Errorf("name: got %v want 128-char string", data["name"])
	}
}

// ─── Public endpoint: /api/v1/system/health ───────────────────────────────────

func TestHealthEndpoint(t *testing.T) {
	app := fiber.New()
	app.Get("/api/v1/system/health", healthHandler(nil))

	req := httptest.NewRequest(http.MethodGet, "/api/v1/system/health", nil)
	resp, err := app.Test(req, -1)
	if err != nil {
		t.Fatalf("app.Test: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status: got %d want 200", resp.StatusCode)
	}
	body := decodeBody(t, resp)
	data := body["data"].(map[string]any)
	if data["status"] != "ok" {
		t.Errorf("status field: got %v want ok", data["status"])
	}
}

// ─── Pair endpoint ────────────────────────────────────────────────────────────

func TestPairEndpoint_CorrectPin(t *testing.T) {
	const pin = "123456"
	const secret = "test-secret"
	hash, err := config.HashPIN(pin)
	if err != nil {
		t.Fatalf("HashPIN: %v", err)
	}
	app := fiber.New()
	app.Post("/api/v1/system/pair", pairHandler(&pinHolder{pinHash: hash}, secret, newPairState(""), nil, slog.New(slog.DiscardHandler)))

	resp := doRequest(t, app, http.MethodPost, "/api/v1/system/pair",
		map[string]string{"pin": pin})
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status: got %d want 200", resp.StatusCode)
	}
	body := decodeBody(t, resp)
	data := body["data"].(map[string]any)
	if _, ok := data["token"].(string); !ok {
		t.Error("expected token string in response data")
	}
}

func TestPairEndpoint_WrongPin(t *testing.T) {
	hash, err := config.HashPIN("correct")
	if err != nil {
		t.Fatalf("HashPIN: %v", err)
	}
	app := fiber.New()
	app.Post("/api/v1/system/pair", pairHandler(&pinHolder{pinHash: hash}, "secret", newPairState(""), nil, slog.New(slog.DiscardHandler)))

	resp := doRequest(t, app, http.MethodPost, "/api/v1/system/pair",
		map[string]string{"pin": "wrong"})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("status: got %d want 401", resp.StatusCode)
	}
}

// ─── JWT middleware ───────────────────────────────────────────────────────────

func TestJWTMiddleware_MissingHeader(t *testing.T) {
	app := fiber.New()
	app.Use(jwtMiddleware("secret", newAuthState()))
	app.Get("/protected", func(c *fiber.Ctx) error { return c.SendString("ok") })

	req := httptest.NewRequest(http.MethodGet, "/protected", nil)
	resp, err := app.Test(req, -1)
	if err != nil {
		t.Fatalf("app.Test: %v", err)
	}
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("status: got %d want 401", resp.StatusCode)
	}
}

func TestJWTMiddleware_ValidToken(t *testing.T) {
	const secret = "test-secret"
	token, err := issueJWT(secret)
	if err != nil {
		t.Fatalf("issueJWT: %v", err)
	}

	app := fiber.New()
	app.Use(jwtMiddleware(secret, newAuthState()))
	app.Get("/protected", func(c *fiber.Ctx) error { return c.SendString("ok") })

	req := httptest.NewRequest(http.MethodGet, "/protected", nil)
	req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", token))
	resp, err := app.Test(req, -1)
	if err != nil {
		t.Fatalf("app.Test: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status: got %d want 200", resp.StatusCode)
	}
}

func TestJWTMiddleware_InvalidToken(t *testing.T) {
	app := fiber.New()
	app.Use(jwtMiddleware("secret", newAuthState()))
	app.Get("/protected", func(c *fiber.Ctx) error { return c.SendString("ok") })

	req := httptest.NewRequest(http.MethodGet, "/protected", nil)
	req.Header.Set("Authorization", "Bearer this.is.not.valid")
	resp, err := app.Test(req, -1)
	if err != nil {
		t.Fatalf("app.Test: %v", err)
	}
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("status: got %d want 401", resp.StatusCode)
	}
}

// ─── issueJWT / validateJWT ──────────────────────────────────────────────────

func TestIssueAndValidateJWT(t *testing.T) {
	const secret = "super-secret"
	token, err := issueJWT(secret)
	if err != nil {
		t.Fatalf("issueJWT: %v", err)
	}
	if !validateJWT(token, secret, newAuthState()) {
		t.Error("validateJWT returned false for a freshly issued token")
	}
}

func TestValidateJWT_WrongSecret(t *testing.T) {
	token, err := issueJWT("correct-secret")
	if err != nil {
		t.Fatalf("issueJWT: %v", err)
	}
	if validateJWT(token, "wrong-secret", newAuthState()) {
		t.Error("validateJWT should return false when secret is wrong")
	}
}

func TestValidateJWT_Empty(t *testing.T) {
	if validateJWT("", "secret", newAuthState()) {
		t.Error("validateJWT should return false for empty token")
	}
}

// ─── State merging (integration) ──────────────────────────────────────────────

func TestSetDeviceState_MergesState(t *testing.T) {
	reg := newTestRegistry(t)
	hub := newTestHub(t)

	// Seed with on=false, brightness=50.
	seedDevice(t, reg, "merge-dev", "Lamp", "Room")

	app := deviceApp(reg, hub)

	// Only update brightness; on should remain as it was.
	resp := doRequest(t, app, http.MethodPost, "/devices/merge-dev/set",
		map[string]any{"brightness": 75})

	if resp.StatusCode != http.StatusOK {
		t.Errorf("status: got %d want 200", resp.StatusCode)
	}
	body := decodeBody(t, resp)
	data := body["data"].(map[string]any)
	state := data["state"].(map[string]any)
	if state["brightness"] != float64(75) {
		t.Errorf("brightness: got %v want 75", state["brightness"])
	}
	// "on" was false originally and should still be present.
	if _, ok := state["on"]; !ok {
		t.Error("expected on key to still exist after partial state update")
	}
}

// ─── GET /devices/:id/energy/monthly ─────────────────────────────────────────

// newTestRegistryWithStore builds an in-memory registry AND returns the backing
// store so tests can seed energy data through RecordEnergyDelta.
func newTestRegistryWithStore(t *testing.T) (*registry.Registry, *registry.Store) {
	t.Helper()
	store, err := registry.NewStore(":memory:", "")
	if err != nil {
		t.Fatalf("registry.NewStore: %v", err)
	}
	reg, err := registry.NewRegistry(store)
	if err != nil {
		t.Fatalf("registry.NewRegistry: %v", err)
	}
	return reg, store
}

func TestGetDeviceMonthlyEnergy_WithTariff(t *testing.T) {
	reg, store := newTestRegistryWithStore(t)
	seedDevice(t, reg, "meter-1", "Power Meter", "")

	// Seed energy: 10 kWh in one month, 25 kWh in another.
	now := time.Now()
	jan := time.Date(now.Year(), time.January, 15, 12, 0, 0, 0, time.UTC)
	feb := time.Date(now.Year(), time.February, 15, 12, 0, 0, 0, time.UTC)
	if err := store.RecordEnergyDelta("meter-1", 100, jan); err != nil {
		t.Fatalf("record jan: %v", err)
	}
	if err := store.RecordEnergyDelta("meter-1", 110, jan.Add(time.Hour)); err != nil {
		t.Fatalf("record jan delta: %v", err)
	}
	if err := store.RecordEnergyDelta("meter-1", 135, feb); err != nil {
		t.Fatalf("record feb: %v", err)
	}

	cs := newTestStoreWithConfig(t, map[string]string{"energy_price_per_kwh": "0.250000"})
	dh := &devicesHandler{reg: reg, hub: newTestHub(t), cs: cs}
	app := fiber.New()
	app.Get("/devices/:id/energy/monthly", dh.getDeviceMonthlyEnergy)

	resp := doRequest(t, app, http.MethodGet, "/devices/meter-1/energy/monthly", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: got %d want 200", resp.StatusCode)
	}

	body := decodeBody(t, resp)
	data, ok := body["data"].([]any)
	if !ok {
		t.Fatalf("expected data array, got %T", body["data"])
	}
	if len(data) != 2 {
		t.Fatalf("expected 2 months, got %d", len(data))
	}

	// Most recent first → February (25 kWh → 6.25), January (10 kWh → 2.50).
	first := data[0].(map[string]any)
	if first["kwh"] != float64(25) {
		t.Errorf("feb kwh = %v; want 25", first["kwh"])
	}
	if first["cost"] != float64(6.25) {
		t.Errorf("feb cost = %v; want 6.25", first["cost"])
	}
	second := data[1].(map[string]any)
	if second["kwh"] != float64(10) {
		t.Errorf("jan kwh = %v; want 10", second["kwh"])
	}
	if second["cost"] != float64(2.5) {
		t.Errorf("jan cost = %v; want 2.5", second["cost"])
	}
}

func TestEnergyCost_DevicePriceOverridesHubPrice(t *testing.T) {
	now := time.Now()
	jan := time.Date(now.Year(), time.January, 15, 12, 0, 0, 0, time.UTC)
	feb := time.Date(now.Year(), time.February, 15, 12, 0, 0, 0, time.UTC)
	day1 := time.Date(now.Year(), now.Month(), 3, 0, 0, 0, 0, time.UTC)
	day2 := time.Date(now.Year(), now.Month(), 5, 0, 0, 0, 0, time.UTC)

	for _, tc := range []struct {
		name    string
		price   float64
		seed    func(*registry.Store) error
		handler func(*devicesHandler) fiber.Handler
		want    []float64
	}{
		{
			name: "monthly", price: 0.29163,
			seed: func(s *registry.Store) error {
				if err := s.RecordEnergyDelta("meter-1", 100, jan); err != nil {
					return err
				}
				if err := s.RecordEnergyDelta("meter-1", 110, jan.Add(time.Hour)); err != nil {
					return err
				}
				return s.RecordEnergyDelta("meter-1", 135, feb)
			},
			handler: func(h *devicesHandler) fiber.Handler { return h.getDeviceMonthlyEnergy },
			want:    []float64{7.29, 2.92},
		},
		{
			name: "daily", price: 0.4,
			seed: func(s *registry.Store) error {
				if err := s.RecordEnergyDelta("meter-1", 100, day1); err != nil {
					return err
				}
				if err := s.RecordEnergyDelta("meter-1", 110, day1.Add(time.Hour)); err != nil {
					return err
				}
				if err := s.RecordEnergyDelta("meter-1", 110, day2); err != nil {
					return err
				}
				return s.RecordEnergyDelta("meter-1", 135, day2.Add(time.Hour))
			},
			handler: func(h *devicesHandler) fiber.Handler { return h.getDeviceDailyEnergy },
			want:    []float64{4, 10},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg, store := newTestRegistryWithStore(t)
			meter := seedDevice(t, reg, "meter-1", "Power Meter", "")
			meter.State["tariff_price_per_kwh"] = tc.price
			if err := reg.Save(meter); err != nil {
				t.Fatalf("save meter: %v", err)
			}
			if err := tc.seed(store); err != nil {
				t.Fatalf("seed energy: %v", err)
			}
			cs := newTestStoreWithConfig(t, map[string]string{"energy_price_per_kwh": "0.250000"})
			dh := &devicesHandler{reg: reg, hub: newTestHub(t), cs: cs}
			app := fiber.New()
			route := "/devices/:id/energy/" + tc.name
			app.Get(route, tc.handler(dh))

			resp := doRequest(t, app, http.MethodGet, "/devices/meter-1/energy/"+tc.name, nil)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status: got %d want 200", resp.StatusCode)
			}
			data := decodeBody(t, resp)["data"].([]any)
			for i, want := range tc.want {
				if got := data[i].(map[string]any)["cost"]; got != want {
					t.Errorf("entry %d cost = %v; want %v", i, got, want)
				}
			}
		})
	}
}

func TestEffectivePrice_FallsBackWhenDevicePriceUnusable(t *testing.T) {
	reg := newTestRegistry(t)
	meter := seedDevice(t, reg, "meter-1", "Power Meter", "")
	meter.State["tariff_price_per_kwh"] = 0
	if err := reg.Save(meter); err != nil {
		t.Fatalf("save meter: %v", err)
	}
	cs := newTestStoreWithConfig(t, map[string]string{"energy_price_per_kwh": "0.250000"})
	dh := &devicesHandler{reg: reg, cs: cs}
	if got := dh.effectivePrice("meter-1"); got != 0.25 {
		t.Errorf("effective price = %v; want hub fallback 0.25", got)
	}
}

func TestGetDeviceMonthlyEnergy_NoTariff(t *testing.T) {
	reg, store := newTestRegistryWithStore(t)
	seedDevice(t, reg, "meter-1", "Power Meter", "")

	now := time.Now()
	if err := store.RecordEnergyDelta("meter-1", 100, now); err != nil {
		t.Fatalf("record: %v", err)
	}
	if err := store.RecordEnergyDelta("meter-1", 142, now.Add(time.Hour)); err != nil {
		t.Fatalf("record delta: %v", err)
	}

	cs := newTestStoreWithConfig(t, map[string]string{})
	dh := &devicesHandler{reg: reg, hub: newTestHub(t), cs: cs}
	app := fiber.New()
	app.Get("/devices/:id/energy/monthly", dh.getDeviceMonthlyEnergy)

	resp := doRequest(t, app, http.MethodGet, "/devices/meter-1/energy/monthly", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: got %d want 200", resp.StatusCode)
	}

	body := decodeBody(t, resp)
	data := body["data"].([]any)
	entry := data[0].(map[string]any)
	if _, ok := entry["cost"]; ok {
		t.Errorf("cost should be omitted without a tariff, got %v", entry["cost"])
	}
	if entry["kwh"] != float64(42) {
		t.Errorf("kwh = %v; want 42", entry["kwh"])
	}
}

// ─── GET /devices/:id/energy/daily ──────────────────────────────────────────

func TestGetDeviceDailyEnergy_WithTariff(t *testing.T) {
	reg, store := newTestRegistryWithStore(t)
	seedDevice(t, reg, "meter-1", "Power Meter", "")

	now := time.Now()
	day1 := time.Date(now.Year(), now.Month(), 3, 0, 0, 0, 0, time.UTC)
	day2 := time.Date(now.Year(), now.Month(), 5, 0, 0, 0, 0, time.UTC)

	// Day 3: 100 → 110 = 10 kWh. Day 5: 110 (no-op) then 110 → 135 = 25 kWh.
	if err := store.RecordEnergyDelta("meter-1", 100, day1); err != nil {
		t.Fatalf("record day3 seed: %v", err)
	}
	if err := store.RecordEnergyDelta("meter-1", 110, day1.Add(time.Hour)); err != nil {
		t.Fatalf("record day3 delta: %v", err)
	}
	if err := store.RecordEnergyDelta("meter-1", 110, day2); err != nil {
		t.Fatalf("record day5 no-op: %v", err)
	}
	if err := store.RecordEnergyDelta("meter-1", 135, day2.Add(time.Hour)); err != nil {
		t.Fatalf("record day5 delta: %v", err)
	}

	cs := newTestStoreWithConfig(t, map[string]string{"energy_price_per_kwh": "0.250000"})
	dh := &devicesHandler{reg: reg, hub: newTestHub(t), cs: cs}
	app := fiber.New()
	app.Get("/devices/:id/energy/daily", dh.getDeviceDailyEnergy)

	resp := doRequest(t, app, http.MethodGet,
		fmt.Sprintf("/devices/meter-1/energy/daily?year=%d&month=%d", now.Year(), int(now.Month())), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: got %d want 200", resp.StatusCode)
	}

	body := decodeBody(t, resp)
	data := body["data"].([]any)
	if len(data) != 2 {
		t.Fatalf("expected 2 days, got %d", len(data))
	}

	// Ordered by day ascending → day 3 first (10 kWh → 2.50), then day 5 (25 → 6.25).
	first := data[0].(map[string]any)
	if first["day"] != float64(3) {
		t.Errorf("first day = %v; want 3", first["day"])
	}
	if first["kwh"] != float64(10) {
		t.Errorf("first kwh = %v; want 10", first["kwh"])
	}
	if first["cost"] != float64(2.5) {
		t.Errorf("first cost = %v; want 2.5", first["cost"])
	}
	second := data[1].(map[string]any)
	if second["day"] != float64(5) {
		t.Errorf("second day = %v; want 5", second["day"])
	}
	if second["kwh"] != float64(25) {
		t.Errorf("second kwh = %v; want 25", second["kwh"])
	}
	if second["cost"] != float64(6.25) {
		t.Errorf("second cost = %v; want 6.25", second["cost"])
	}
}

func TestGetDeviceDailyEnergy_DefaultsToCurrentMonth(t *testing.T) {
	reg, store := newTestRegistryWithStore(t)
	seedDevice(t, reg, "meter-1", "Power Meter", "")

	now := time.Now()
	if err := store.RecordEnergyDelta("meter-1", 50, now); err != nil {
		t.Fatalf("record seed: %v", err)
	}
	if err := store.RecordEnergyDelta("meter-1", 62, now.Add(time.Hour)); err != nil {
		t.Fatalf("record delta: %v", err)
	}

	cs := newTestStoreWithConfig(t, map[string]string{})
	dh := &devicesHandler{reg: reg, hub: newTestHub(t), cs: cs}
	app := fiber.New()
	app.Get("/devices/:id/energy/daily", dh.getDeviceDailyEnergy)

	// No query params → current month.
	resp := doRequest(t, app, http.MethodGet, "/devices/meter-1/energy/daily", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: got %d want 200", resp.StatusCode)
	}

	body := decodeBody(t, resp)
	data := body["data"].([]any)
	if len(data) != 1 {
		t.Fatalf("expected 1 day, got %d", len(data))
	}
	entry := data[0].(map[string]any)
	if entry["day"] != float64(now.Day()) {
		t.Errorf("day = %v; want %d", entry["day"], now.Day())
	}
	if entry["kwh"] != float64(12) {
		t.Errorf("kwh = %v; want 12", entry["kwh"])
	}
	if _, ok := entry["cost"]; ok {
		t.Errorf("cost should be omitted without a tariff, got %v", entry["cost"])
	}
}

func TestUpdateDeviceMetadata_ReservedKeysRejectedAndHiddenMustBeBool(t *testing.T) {
	reg := newTestRegistry(t)
	seedDevice(t, reg, "dev-1", "Lamp", "Living")
	app := deviceApp(reg, newTestHub(t))

	resp := doRequest(t, app, http.MethodPatch, "/devices/dev-1/metadata", map[string]any{"ui": "corrupt"})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("PATCH with ui key: status %d, want 400", resp.StatusCode)
	}
	resp = doRequest(t, app, http.MethodPatch, "/devices/dev-1/metadata", map[string]any{"hidden": "true"})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("PATCH with string hidden: status %d, want 400", resp.StatusCode)
	}
}

func TestUpdateDeviceMetadata_MergesDeletesAndKeepsHiddenBoolean(t *testing.T) {
	reg := newTestRegistry(t)
	d := seedDevice(t, reg, "dev-1", "Lamp", "Living")
	d.Metadata = map[string]any{"hidden": true, "zone": "old"}
	if err := reg.Save(d); err != nil {
		t.Fatalf("seed metadata: %v", err)
	}
	app := deviceApp(reg, newTestHub(t))

	resp := doRequest(t, app, http.MethodPatch, "/devices/dev-1/metadata", map[string]any{
		"zone": nil,
		"note": "hello",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PATCH status %d, want 200: %v", resp.StatusCode, decodeBody(t, resp))
	}
	updated, err := reg.GetByID("dev-1")
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if updated.Metadata["hidden"] != true {
		t.Errorf("hidden = %v, want true", updated.Metadata["hidden"])
	}
	if _, ok := updated.Metadata["zone"]; ok {
		t.Error("zone should have been deleted by null PATCH")
	}
	if updated.Metadata["note"] != "hello" {
		t.Errorf("note = %v, want hello", updated.Metadata["note"])
	}
}
