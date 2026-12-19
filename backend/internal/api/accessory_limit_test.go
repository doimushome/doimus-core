package api

import (
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/doimus/backend/internal/entitlement"
	"github.com/doimus/backend/internal/registry"
	"github.com/gofiber/fiber/v2"
)

// entitlementApp mounts the devices handler with an entitlement store, so the
// paid-plan gate is live for these requests.
func entitlementApp(reg *registry.Registry, ent *entitlement.Store) *fiber.App {
	app := fiber.New()
	dh := &devicesHandler{reg: reg, hub: NewHub(slog.New(slog.DiscardHandler)), ent: ent}
	app.Post("/devices/:id/set", dh.setDeviceState)
	app.Patch("/devices/:id/metadata", dh.updateDeviceMetadata)
	return app
}

// TestAccessoryLimitBlocksCommands covers the paid-plan gate at the REST
// boundary: an accessory the hub marked over-limit answers 403 with the code
// the app turns into the unlock prompt, and a hub unlocked by a plan accepts
// the same command.
func TestAccessoryLimitBlocksCommands(t *testing.T) {
	reg := newTestRegistry(t)
	device := &registry.Device{
		ID:           "lamp-11",
		Name:         "Lamp 11",
		Type:         registry.DeviceType("light"),
		PluginID:     "doimus-hue",
		Capabilities: []string{"on"},
		State:        map[string]any{"on": false},
		Metadata:     map[string]any{"accessory_limit": true},
	}
	if err := reg.Save(device); err != nil {
		t.Fatalf("save device: %v", err)
	}

	// A store with no record keeps the free allowance: the flagged device is
	// read-only and the request is refused before the plugin is asked.
	ent := entitlement.New(nil)
	app := entitlementApp(reg, ent)

	resp := doRequest(t, app, http.MethodPost, "/devices/lamp-11/set", map[string]any{"on": true})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", resp.StatusCode)
	}
	body := decodeBody(t, resp)
	if body["code"] != "accessory_limit" {
		t.Fatalf("code = %v, want accessory_limit", body["code"])
	}

	// Unlocking the hub (a lifetime plan in this test) lifts the restriction.
	if err := ent.Set(entitlement.Record{Status: "active", Lifetime: true}); err != nil {
		t.Fatalf("set entitlement: %v", err)
	}
	resp = doRequest(t, app, http.MethodPost, "/devices/lamp-11/set", map[string]any{"on": true})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status after unlock = %d, want 200", resp.StatusCode)
	}
	resp.Body.Close()
}

func entitlementStatusApp(reg *registry.Registry, ent *entitlement.Store) *fiber.App {
	app := fiber.New()
	reconcile := func() {
		for _, d := range ent.Reconcile(reg.GetAll()) {
			_ = reg.Save(d)
		}
	}
	eh := &entitlementHandler{
		ent:       ent,
		reconcile: reconcile,
		devices:   reg.GetAll,
		log:       slog.New(slog.DiscardHandler),
	}
	app.Get("/entitlement", eh.getEntitlement)
	app.Put("/entitlement", eh.setEntitlement)
	return app
}

// TestEntitlementReportsUsage covers the usage fields the app renders: the
// live count of real accessories, how many are flagged over the free limit,
// and that an unlock clears the over-limit count immediately.
func TestEntitlementReportsUsage(t *testing.T) {
	reg := newTestRegistry(t)
	base := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < entitlement.FreeAccessoryLimit+2; i++ {
		d := &registry.Device{
			ID:        "lamp-" + string(rune('a'+i)),
			Type:      registry.DeviceType("light"),
			PluginID:  "doimus-hue",
			CreatedAt: base.Add(time.Duration(i) * time.Minute),
		}
		if err := reg.Save(d); err != nil {
			t.Fatalf("save device: %v", err)
		}
	}
	if err := reg.Save(&registry.Device{ID: "weather-core"}); err != nil {
		t.Fatalf("save hub-owned service: %v", err)
	}
	if err := reg.Save(&registry.Device{ID: "intel", PluginID: "doimus-ai", Metadata: map[string]any{"kind": "intelligence"}}); err != nil {
		t.Fatalf("save intelligence card: %v", err)
	}

	ent := entitlement.New(nil)
	app := entitlementStatusApp(reg, ent)

	resp := doRequest(t, app, http.MethodGet, "/entitlement", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	data := decodeBody(t, resp)["data"].(map[string]any)
	if data["used"] != float64(entitlement.FreeAccessoryLimit+2) {
		t.Fatalf("used = %v, want %d", data["used"], entitlement.FreeAccessoryLimit+2)
	}
	if data["over_limit"] != float64(0) {
		t.Fatalf("over_limit before reconcile = %v, want 0", data["over_limit"])
	}
	if data["free_limit"] != float64(entitlement.FreeAccessoryLimit) {
		t.Fatalf("free_limit = %v, want %d", data["free_limit"], entitlement.FreeAccessoryLimit)
	}

	// Apply the free-tier flags, as the plugin manager does on registration.
	for _, d := range ent.Reconcile(reg.GetAll()) {
		if err := reg.Save(d); err != nil {
			t.Fatalf("save flagged device: %v", err)
		}
	}
	resp = doRequest(t, app, http.MethodGet, "/entitlement", nil)
	data = decodeBody(t, resp)["data"].(map[string]any)
	if data["over_limit"] != float64(2) {
		t.Fatalf("over_limit after reconcile = %v, want 2", data["over_limit"])
	}

	resp = doRequest(t, app, http.MethodPut, "/entitlement", map[string]any{
		"status":   "active",
		"lifetime": true,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("unlock status = %d, want 200", resp.StatusCode)
	}
	data = decodeBody(t, resp)["data"].(map[string]any)
	if data["unlimited"] != true {
		t.Fatalf("unlimited = %v, want true", data["unlimited"])
	}
	if data["over_limit"] != float64(0) {
		t.Fatalf("over_limit after unlock = %v, want 0", data["over_limit"])
	}
	if data["used"] != float64(entitlement.FreeAccessoryLimit+2) {
		t.Fatalf("used after unlock = %v, want %d", data["used"], entitlement.FreeAccessoryLimit+2)
	}
}

// TestAccessoryLimitMetadataIsHubOwned proves a client cannot clear the cap
// marker by PATCHing device metadata.
func TestAccessoryLimitMetadataIsHubOwned(t *testing.T) {
	reg := newTestRegistry(t)
	device := &registry.Device{
		ID:           "lamp-11",
		Type:         registry.DeviceType("light"),
		PluginID:     "doimus-hue",
		Capabilities: []string{"on"},
		Metadata:     map[string]any{"accessory_limit": true},
	}
	if err := reg.Save(device); err != nil {
		t.Fatalf("save device: %v", err)
	}

	app := entitlementApp(reg, entitlement.New(nil))
	resp := doRequest(t, app, http.MethodPatch, "/devices/lamp-11/metadata", map[string]any{"accessory_limit": false})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", resp.StatusCode)
	}
	resp.Body.Close()

	updated, err := reg.GetByID("lamp-11")
	if err != nil {
		t.Fatalf("get device: %v", err)
	}
	if flag, _ := updated.Metadata["accessory_limit"].(bool); !flag {
		t.Fatal("hub-owned accessory_limit flag was cleared by a client PATCH")
	}
}
