package api

import (
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/doimus/backend/internal/ai"
	"github.com/doimus/backend/internal/registry"
	"github.com/gofiber/fiber/v2"
)

type aiTestForwarder struct {
	calls      []ai.Command
	broadcasts []ai.Command
}

func (f *aiTestForwarder) SetValueToDevice(deviceID, key string, value any) {
	f.calls = append(f.calls, ai.Command{DeviceID: deviceID, State: map[string]any{key: value}})
}

func (f *aiTestForwarder) BroadcastHubDeviceState(deviceID string, state map[string]any) {
	copied := make(map[string]any, len(state))
	for key, value := range state {
		copied[key] = value
	}
	f.broadcasts = append(f.broadcasts, ai.Command{DeviceID: deviceID, State: copied})
}

func TestAIConfigEndpointPersistsAndAppliesImmediately(t *testing.T) {
	dataDir := t.TempDir()
	t.Setenv("DOIMUS_DATA", dataDir)
	cfgPath := filepath.Join(dataDir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("server:\n  port: 8765\nai:\n  enabled: true\n"), 0600); err != nil {
		t.Fatal(err)
	}

	engine := ai.New(ai.Config{}, nil)
	handler := newAIHandler(engine, nil, nil, nil, slog.New(slog.DiscardHandler))
	app := fiber.New()
	app.Get("/ai/config", handler.HandleGetConfig)
	app.Put("/ai/config", handler.HandleSetConfig)

	resp := doRequest(t, app, http.MethodGet, "/ai/config", nil)
	body := decodeBody(t, resp)
	if resp.StatusCode != http.StatusOK || body["data"].(map[string]any)["allow_sensitive_control"] != false {
		t.Fatalf("initial config response = %d %v", resp.StatusCode, body)
	}

	resp = doRequest(t, app, http.MethodPut, "/ai/config", map[string]any{"allow_sensitive_control": true})
	body = decodeBody(t, resp)
	if resp.StatusCode != http.StatusOK || !engine.ConfigSnapshot().AllowSensitiveControl {
		t.Fatalf("PUT response = %d %v, engine config = %+v", resp.StatusCode, body, engine.ConfigSnapshot())
	}

	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "allow_sensitive_control: true") {
		t.Fatalf("config file did not record the toggle: %s", raw)
	}

	resp = doRequest(t, app, http.MethodPut, "/ai/config", map[string]any{})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("missing field status = %d, want 400", resp.StatusCode)
	}
}

func TestConcurrentAIConfigWritesKeepDiskAndEngineInSync(t *testing.T) {
	dataDir := t.TempDir()
	t.Setenv("DOIMUS_DATA", dataDir)
	cfgPath := filepath.Join(dataDir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("server:\n  port: 8765\n  secret: abc123\n"), 0600); err != nil {
		t.Fatal(err)
	}

	engine := ai.New(ai.Config{}, nil)
	handler := newAIHandler(engine, nil, nil, nil, slog.New(slog.DiscardHandler))
	app := fiber.New()
	app.Put("/ai/config", handler.HandleSetConfig)

	statuses := make([]int, 2)
	var wg sync.WaitGroup
	for i, allow := range []bool{true, false} {
		wg.Add(1)
		go func(i int, allow bool) {
			defer wg.Done()
			resp := doRequest(t, app, http.MethodPut, "/ai/config", map[string]any{"allow_sensitive_control": allow})
			statuses[i] = resp.StatusCode
		}(i, allow)
	}
	wg.Wait()
	for i, status := range statuses {
		if status != http.StatusOK {
			t.Fatalf("PUT %d status = %d, want 200", i, status)
		}
	}

	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Contains(string(raw), "allow_sensitive_control: true")
	if engine.ConfigSnapshot().AllowSensitiveControl != want {
		t.Fatalf("engine policy = %v but file says %v:\n%s", engine.ConfigSnapshot().AllowSensitiveControl, want, raw)
	}
}

func TestAIConfirmRevalidatesAndApplies(t *testing.T) {
	reg := newTestRegistry(t)
	if err := reg.Save(&registry.Device{
		ID:           "lamp",
		Name:         "Living room lamp",
		Type:         registry.TypeLight,
		PluginID:     "test-plugin",
		State:        map[string]any{"on": false},
		Capabilities: []string{"on"},
	}); err != nil {
		t.Fatalf("save device: %v", err)
	}

	engine := ai.New(ai.Config{}, nil)
	engine.SetClient(ai.NewClientMock())
	forwarder := &aiTestForwarder{}
	handler := newAIHandler(engine, reg, newTestHub(t), forwarder, slog.New(slog.DiscardHandler))
	app := fiber.New()
	app.Post("/ai/confirm", handler.HandleConfirm)

	resp := doRequest(t, app, http.MethodPost, "/ai/confirm", map[string]any{
		"commands": []map[string]any{{
			"name":      "set_power",
			"arguments": map[string]any{"device": "lamp", "action": "on"},
		}},
	})
	body := decodeBody(t, resp)
	if resp.StatusCode != http.StatusOK || body["data"].(map[string]any)["applied"] != true {
		t.Fatalf("confirm response = %d %v", resp.StatusCode, body)
	}
	device, err := reg.GetByID("lamp")
	if err != nil {
		t.Fatal(err)
	}
	if device.State["on"] != true || len(forwarder.calls) != 1 {
		t.Fatalf("confirm did not actuate: state=%v calls=%+v", device.State, forwarder.calls)
	}

	resp = doRequest(t, app, http.MethodPost, "/ai/confirm", map[string]any{
		"commands": []map[string]any{{
			"name":      "reboot_lamp",
			"arguments": map[string]any{"device": "lamp", "on": false},
		}},
	})
	body = decodeBody(t, resp)
	if resp.StatusCode != http.StatusOK || body["data"].(map[string]any)["applied"] != false || len(forwarder.calls) != 1 {
		t.Fatalf("invented tool must not actuate: %d %v calls=%+v", resp.StatusCode, body, forwarder.calls)
	}
}

func TestAICommandAppliesAndForwardsValidatedAction(t *testing.T) {
	reg := newTestRegistry(t)
	if err := reg.Save(&registry.Device{
		ID:           "lamp",
		Name:         "Living room lamp",
		Type:         registry.TypeLight,
		PluginID:     "test-plugin",
		State:        map[string]any{"on": false},
		Capabilities: []string{"on"},
	}); err != nil {
		t.Fatalf("save device: %v", err)
	}

	engine := ai.New(ai.Config{}, nil)
	engine.SetClient(ai.NewClientMock())
	forwarder := &aiTestForwarder{}
	handler := newAIHandler(engine, reg, newTestHub(t), forwarder, slog.New(slog.DiscardHandler))

	app := fiber.New()
	app.Post("/ai/command", handler.HandleCommand)
	resp := doRequest(t, app, http.MethodPost, "/ai/command", map[string]string{
		"text": "turn on the living room light",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want %d", resp.StatusCode, http.StatusOK)
	}

	device, err := reg.GetByID("lamp")
	if err != nil {
		t.Fatalf("get updated device: %v", err)
	}
	if device.State["on"] != true {
		t.Fatalf("device on = %v, want true", device.State["on"])
	}
	if len(forwarder.calls) != 1 || forwarder.calls[0].DeviceID != "lamp" || forwarder.calls[0].State["on"] != true {
		t.Fatalf("forwarded calls = %+v, want lamp on=true", forwarder.calls)
	}
}
