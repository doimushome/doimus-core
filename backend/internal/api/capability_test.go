package api

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/doimus/backend/internal/registry"
	"github.com/gofiber/fiber/v2"
)

func TestCapabilitiesEndpoint(t *testing.T) {
	app := fiber.New()
	app.Get("/capabilities", capabilitiesHandler)

	resp := doRequest(t, app, http.MethodGet, "/capabilities", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d; want 200", resp.StatusCode)
	}
	data, ok := decodeBody(t, resp)["data"].(map[string]any)
	if !ok {
		t.Fatal("missing data object")
	}
	caps, ok := data["capabilities"].([]any)
	if !ok || len(caps) == 0 {
		t.Fatal("capabilities list missing or empty")
	}
	found := false
	for _, raw := range caps {
		entry, _ := raw.(map[string]any)
		if entry["key"] == "on" {
			found = true
			if entry["type"] != "boolean" || entry["writable"] != true {
				t.Errorf("on definition = %v; want boolean writable", entry)
			}
		}
	}
	if !found {
		t.Error("catalog does not include 'on'")
	}
}

func TestCreateAutomation_ValidatesActionCapabilities(t *testing.T) {
	eng, reg := newTestEngine(t)
	if err := reg.Save(&registry.Device{
		ID: "light-1", Name: "Lamp", Type: registry.TypeLight,
		Capabilities: []string{"on"}, State: map[string]any{"on": false},
	}); err != nil {
		t.Fatalf("save device: %v", err)
	}
	app := automationApp(eng, reg)

	body := map[string]any{
		"name":    "Bad key",
		"enabled": true,
		"when":    map[string]any{"type": "time", "time": "08:00"},
		"then": []any{map[string]any{
			"device_ids": []string{"light-1"},
			"state":      map[string]any{"brightness": 50},
		}},
	}
	resp := doRequest(t, app, http.MethodPost, "/automations", body)
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("unsupported key status = %d; want 422", resp.StatusCode)
	}
	if msg, _ := decodeBody(t, resp)["error"].(string); !strings.Contains(msg, "brightness") {
		t.Errorf("error = %q; want mention of brightness", msg)
	}

	body["then"] = []any{map[string]any{
		"device_ids": []string{"light-1"},
		"state":      map[string]any{"on": "yes"},
	}}
	resp = doRequest(t, app, http.MethodPost, "/automations", body)
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("wrong value type status = %d; want 422", resp.StatusCode)
	}

	body["then"] = []any{map[string]any{
		"device_ids": []string{"light-1"},
		"state":      map[string]any{"on": true},
	}}
	resp = doRequest(t, app, http.MethodPost, "/automations", body)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("valid automation status = %d; want 201", resp.StatusCode)
	}
}

func TestDeviceSamplesCSV(t *testing.T) {
	store, err := registry.NewStore(":memory:", "")
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	reg, err := registry.NewRegistry(store)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	if err := reg.Save(&registry.Device{ID: "meter-1", Name: "Meter", Type: registry.TypeMeter}); err != nil {
		t.Fatalf("save device: %v", err)
	}
	power := 123.5
	if err := store.RecordDeviceSample(&registry.DeviceSample{
		DeviceID: "meter-1", Power: &power, SampledAt: time.Now(),
	}); err != nil {
		t.Fatalf("RecordDeviceSample: %v", err)
	}

	h := &devicesHandler{reg: reg, hub: NewHub(slog.New(slog.DiscardHandler)), log: slog.New(slog.DiscardHandler)}
	app := fiber.New()
	app.Get("/devices/:id/samples.csv", h.getDeviceSamplesCSV)

	req := httptest.NewRequest(http.MethodGet, "/devices/meter-1/samples.csv", nil)
	resp, err := app.Test(req, -1)
	if err != nil {
		t.Fatalf("app.Test: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d; want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/csv") {
		t.Errorf("Content-Type = %q; want text/csv", ct)
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 2 {
		t.Fatalf("csv lines = %d (%q); want header + 1 row", len(lines), string(raw))
	}
	if !strings.HasPrefix(lines[0], "sampled_at,power,") {
		t.Errorf("header = %q", lines[0])
	}
	if !strings.Contains(lines[1], ",123.5,") {
		t.Errorf("row = %q; want power 123.5", lines[1])
	}
}
