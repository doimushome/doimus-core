package plugin

import (
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/doimus/backend/internal/permission"
	"github.com/doimus/backend/internal/registry"
)

// ─── Orchestration: permissions, gates, cross-plugin commands ────────────────

func declaredPlugin(id string, perms ...string) *Plugin {
	return &Plugin{
		ID:          id,
		PackageName: id,
		DisplayName: id,
		Status:      "running",
		Permissions: permission.Resolve(perms),
	}
}

func TestGrantsLegacyUnrestricted(t *testing.T) {
	// A plugin that declares no permissions keeps everything, including the
	// foreign-state writes that used to be unchecked: the gate replaces an
	// accidental openness with a deliberate grant, not a regression.
	for _, key := range []string{"devices:read", "devices:write", "devices:virtual"} {
		if !grants(nil, key) {
			t.Errorf("empty list should grant %q", key)
		}
	}
}

func TestGrantsDeclaredListIsExact(t *testing.T) {
	keys := permission.Keys(declaredPlugin("orch", "devices:read").Permissions)
	if !grants(keys, "devices:read") {
		t.Error("declared devices:read should grant")
	}
	// Read must not imply write — the consent split is the point.
	if grants(keys, "devices:write") {
		t.Error("devices:read must not grant devices:write")
	}
	if grants(keys, "devices:virtual") {
		t.Error("devices:read must not grant devices:virtual")
	}
}

func TestHandleDeviceUpdateForeignGate(t *testing.T) {
	hub := &countingHub{}
	m, reg := newTestManagerForDeviceUpdates(t, hub)
	owner := declaredPlugin("owner")
	if err := reg.Save(&registry.Device{
		ID: "bulb-1", Name: "Bulb", Type: registry.TypeLight,
		PluginID: "owner", State: map[string]any{"on": true},
	}); err != nil {
		t.Fatalf("save: %v", err)
	}

	// Declared permissions without devices:write → foreign state is refused.
	watcher := declaredPlugin("watcher", "devices:read")
	m.handleDeviceUpdate(watcher, "bulb-1", map[string]any{"on": false})
	dev, _ := reg.GetByID("bulb-1")
	if dev.State["on"] != true {
		t.Fatal("foreign update without devices:write must not land")
	}

	// Declared with devices:write → allowed.
	controller := declaredPlugin("controller", "devices:read", "devices:write")
	m.handleDeviceUpdate(controller, "bulb-1", map[string]any{"on": false})
	dev, _ = reg.GetByID("bulb-1")
	if dev.State["on"] != false {
		t.Fatal("foreign update with devices:write must land")
	}

	// Legacy plugin → allowed (unchanged behavior).
	legacy := &Plugin{ID: "legacy"}
	m.handleDeviceUpdate(legacy, "bulb-1", map[string]any{"on": true})
	dev, _ = reg.GetByID("bulb-1")
	if dev.State["on"] != true {
		t.Fatal("legacy plugin foreign update must keep working")
	}

	// Own-device updates are never gated.
	m.handleDeviceUpdate(owner, "bulb-1", map[string]any{"on": false})
	dev, _ = reg.GetByID("bulb-1")
	if dev.State["on"] != false {
		t.Fatal("owner update must land")
	}
}

func TestBroadcastHubDeviceStateDeliversHubSourceEvent(t *testing.T) {
	m, reg := newTestManagerForDeviceUpdates(t, &countingHub{})
	if err := reg.Save(&registry.Device{
		ID: "bulb-1", Name: "Bulb", Type: registry.TypeLight,
		PluginID:     "zigbee",
		State:        map[string]any{"on": true, "brightness": 80},
		Capabilities: []string{"on", "brightness"},
	}); err != nil {
		t.Fatalf("save: %v", err)
	}

	messages := make(chan []byte, 4)
	host := &Host{writeCh: messages}
	subscriber := &Sandbox{
		cfg:             SandboxConfig{PluginID: "adaptive-lighting", Log: slog.New(slog.DiscardHandler)},
		eventSubscribed: true,
	}
	subscriber.setHost(host)
	m.sandboxes["adaptive-lighting"] = subscriber

	m.BroadcastHubDeviceState("bulb-1", map[string]any{"brightness": 12})
	select {
	case payload := <-messages:
		var msg outgoingMessage
		if err := json.Unmarshal(payload, &msg); err != nil {
			t.Fatalf("decode device_event: %v", err)
		}
		if msg.Type != "device_event" || msg.DeviceID != "bulb-1" || msg.SourcePluginID != HubDeviceEventSource {
			t.Fatalf("unexpected hub event: %+v", msg)
		}
		if msg.State["brightness"] != float64(12) {
			t.Fatalf("hub event brightness = %v, want 12", msg.State["brightness"])
		}
	default:
		t.Fatal("subscribed sandbox did not receive the hub device_event")
	}

	// Unknown devices and nil receivers are quiet no-ops, matching the
	// fire-and-forget forwarding used by hub write paths.
	m.BroadcastHubDeviceState("missing", map[string]any{"brightness": 1})
	var nilManager *Manager
	nilManager.BroadcastHubDeviceState("bulb-1", map[string]any{"brightness": 1})
	select {
	case payload := <-messages:
		t.Fatalf("unexpected extra event: %s", payload)
	default:
	}
}

func TestHandleDeviceCommandMirrorsAndBroadcasts(t *testing.T) {
	hub := &countingHub{}
	m, reg := newTestManagerForDeviceUpdates(t, hub)
	if err := reg.Save(&registry.Device{
		ID: "bulb-1", Name: "Bulb", Type: registry.TypeLight,
		PluginID: "zigbee", State: map[string]any{"color_temp": 500},
		Capabilities: []string{"on", "brightness", "color_temp"},
	}); err != nil {
		t.Fatalf("save: %v", err)
	}
	// zigbee's sandbox is absent → SetValueToDevice no-ops; the mirror and the
	// broadcast must still happen (same order the automation engine uses).
	m.handleDeviceCommand("adaptive-lighting", "bulb-1", "color_temp", 300)

	dev, err := reg.GetByID("bulb-1")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if v := dev.State["color_temp"]; v != 300 {
		t.Fatalf("commanded value should be mirrored, got %v (%T)", dev.State["color_temp"], dev.State["color_temp"])
	}
	if hub.deviceUpdateCount() != 1 {
		t.Fatalf("command should broadcast one device_updated, got %d", hub.deviceUpdateCount())
	}
}

func TestHandleDeviceCommandDropsBadKeys(t *testing.T) {
	m, reg := newTestManagerForDeviceUpdates(t, &countingHub{})
	if err := reg.Save(&registry.Device{
		ID: "bulb-1", Name: "Bulb", Type: registry.TypeLight,
		PluginID: "zigbee", State: map[string]any{"on": true},
	}); err != nil {
		t.Fatalf("save: %v", err)
	}
	m.handleDeviceCommand("eviler", "bulb-1", "", true)
	m.handleDeviceCommand("eviler", "bulb-1", "_secret", "x")
	m.handleDeviceCommand("eviler", "ghost", "on", true)

	dev, _ := reg.GetByID("bulb-1")
	if dev.State["on"] != true {
		t.Fatal("invalid key must not change state")
	}
	if _, ok := dev.State["_secret"]; ok {
		t.Fatal("internal key leaked into state")
	}
}

func TestHandleDeviceCommandDropsUndeclaredKey(t *testing.T) {
	// The REST path refuses keys outside a device's capabilities; the plugin
	// command path must not be the loophole that injects them anyway.
	hub := &countingHub{}
	m, reg := newTestManagerForDeviceUpdates(t, hub)
	if err := reg.Save(&registry.Device{
		ID: "bulb-1", Name: "Bulb", Type: registry.TypeLight,
		PluginID:     "zigbee",
		State:        map[string]any{"on": true},
		Capabilities: []string{"on", "brightness"},
	}); err != nil {
		t.Fatalf("save: %v", err)
	}

	m.handleDeviceCommand("orch", "bulb-1", "color_temp", 3000)

	dev, _ := reg.GetByID("bulb-1")
	if _, ok := dev.State["color_temp"]; ok {
		t.Fatal("undeclared key must not reach the device state")
	}
	if hub.deviceUpdateCount() != 0 {
		t.Fatalf("a dropped command must not broadcast, got %d", hub.deviceUpdateCount())
	}

	// The declared key still goes through.
	m.handleDeviceCommand("orch", "bulb-1", "brightness", 40)
	dev, _ = reg.GetByID("bulb-1")
	if dev.State["brightness"] != 40 {
		t.Fatalf("declared key should be mirrored, got %v", dev.State["brightness"])
	}
}

func TestTakeCommandTokenBurstThenThrottle(t *testing.T) {
	m, _ := newTestManagerForDeviceUpdates(t, &countingHub{})
	for i := 0; i < commandBurst; i++ {
		if !m.takeCommandToken("orch") {
			t.Fatalf("token %d of burst should succeed", i)
		}
	}
	if m.takeCommandToken("orch") {
		t.Fatal("budget should be exhausted after the burst")
	}
	// A different plugin has its own budget.
	if !m.takeCommandToken("other") {
		t.Fatal("budgets are per-plugin")
	}
	// Refill: time travel one token's worth.
	m.commandBudgetMu.Lock()
	m.commandBudget["orch"].last = time.Now().Add(-time.Second)
	m.commandBudgetMu.Unlock()
	if !m.takeCommandToken("orch") {
		t.Fatal("one second of refill should buy one token")
	}
}

func TestRegistrationAdoption(t *testing.T) {
	m, _ := newTestManagerForDeviceUpdates(t, &countingHub{})
	// A running owner is protected.
	m.sandboxes["hue"] = &Sandbox{}
	if adopt, why := m.registrationAdoption(&registry.Device{ID: "l1", PluginID: "hue"}, "thief"); adopt {
		t.Fatalf("must refuse a running owner's id: %s", why)
	}
	// Hub-owned ids are never adoptable.
	if adopt, _ := m.registrationAdoption(&registry.Device{ID: "weather-core", PluginID: ""}, "squatter"); adopt {
		t.Fatal("must refuse hub-owned id")
	}
	// A dead owner's id can be adopted (replace-a-retired-plugin flow).
	if adopt, _ := m.registrationAdoption(&registry.Device{ID: "l2", PluginID: "gone"}, "successor"); !adopt {
		t.Fatal("must allow adoption from a non-running owner")
	}
}

// ─── Sandbox-side gates (protocol enforcement, not the runner) ───────────────

// newGateSandbox builds a Sandbox whose callbacks record what got through.
// Its host is a real Host struct parked above a capture channel: send()
// marshals into writeCh, so tests drain bytes and unmarshal them.
func newGateSandbox(perms []string) (*Sandbox, *gateRec, chan []byte) {
	rec := &gateRec{}
	out := make(chan []byte, 16)
	h := &Host{writeCh: out}
	sb := &Sandbox{cfg: SandboxConfig{
		PluginID:    "p",
		Permissions: perms,
		Log:         slog.New(slog.DiscardHandler),
		OnEventSubscribe: func() json.RawMessage {
			rec.subscribed = true
			return json.RawMessage(`[{"id":"bulb-1"}]`)
		},
		OnDeviceCommand: func(_, deviceID, key string, value any) {
			rec.commands = append(rec.commands, deviceID+"|"+key)
		},
		OnDevice: func(*registry.Device) {
			rec.registers++
		},
		OnWarning: func(_, code, message string) {
			rec.warnings = append(rec.warnings, code)
		},
	}}
	sb.host = h
	return sb, rec, out
}

type gateRec struct {
	commands   []string
	subscribed bool
	registers  int
	warnings   []string
}

func TestSandboxSubscribeGate(t *testing.T) {
	// Declared list without devices:read → refused, not subscribed, no bytes.
	sb, rec, out := newGateSandbox([]string{"camera"})
	sb.handleMessage(incomingMessage{Type: "subscribe_events"})
	if rec.subscribed {
		t.Fatal("subscribe must require devices:read")
	}
	if len(rec.warnings) == 0 || rec.warnings[0] != "permission_denied" {
		t.Fatalf("denial must surface as a warning, got %v", rec.warnings)
	}
	select {
	case <-out:
		t.Fatal("denied subscribe must not send a snapshot")
	default:
	}

	// With devices:read → subscribed and the snapshot reply lands on the wire.
	sb, rec, out = newGateSandbox([]string{"devices:read"})
	sb.handleMessage(incomingMessage{Type: "subscribe_events"})
	if !rec.subscribed {
		t.Fatal("devices:read must allow subscribe")
	}
	var msg outgoingMessage
	select {
	case data := <-out:
		if err := json.Unmarshal(data, &msg); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
	default:
		t.Fatal("snapshot not sent after accepted subscribe")
	}
	if msg.Type != "device_snapshot" || !strings.Contains(string(msg.Devices), "bulb-1") {
		t.Fatalf("snapshot payload: %+v", msg)
	}

	// Legacy unrestricted → subscribed (ariston-heater, alexa keep working).
	sb, rec, _ = newGateSandbox(nil)
	sb.handleMessage(incomingMessage{Type: "subscribe_events"})
	if !rec.subscribed {
		t.Fatal("legacy plugin must keep subscribing")
	}
}

func TestSandboxDeviceCommandGate(t *testing.T) {
	sb, rec, _ := newGateSandbox([]string{"devices:read"})
	sb.handleMessage(incomingMessage{Type: "device_command", DeviceID: "bulb-1", Key: "on", Value: true})
	if len(rec.commands) != 0 {
		t.Fatal("read must not imply write on the device_command path too")
	}

	sb, rec, _ = newGateSandbox([]string{"devices:write"})
	sb.handleMessage(incomingMessage{Type: "device_command", DeviceID: "bulb-1", Key: "on", Value: true})
	if len(rec.commands) != 1 {
		t.Fatalf("devices:write must allow the command, got %v", rec.commands)
	}

	sb, rec, _ = newGateSandbox(nil)
	sb.handleMessage(incomingMessage{Type: "device_command", DeviceID: "bulb-1", Key: "on", Value: true})
	if len(rec.commands) != 1 {
		t.Fatal("legacy plugin command must pass")
	}
}

func TestSandboxVirtualRegisterGate(t *testing.T) {
	dev, _ := json.Marshal(map[string]any{
		"id": "adaptive-lighting-status", "name": "Adaptive Lighting",
		"type": "sensor", "metadata": map[string]any{"virtual": true},
	})

	sb, rec, _ := newGateSandbox([]string{"devices:read"})
	sb.handleMessage(incomingMessage{Type: "device_register", Device: dev})
	if rec.registers != 0 {
		t.Fatal("virtual registration must require devices:virtual")
	}

	sb, rec, _ = newGateSandbox([]string{"devices:virtual"})
	sb.handleMessage(incomingMessage{Type: "device_register", Device: dev})
	if rec.registers != 1 {
		t.Fatal("devices:virtual must allow virtual registration")
	}

	// Non-virtual devices are unaffected by the gate.
	plain, _ := json.Marshal(map[string]any{"id": "bulb-9", "name": "Bulb", "type": "light"})
	sb, rec, _ = newGateSandbox([]string{"devices:read"})
	sb.handleMessage(incomingMessage{Type: "device_register", Device: plain})
	if rec.registers != 1 {
		t.Fatal("non-virtual registration must not be gated")
	}
}

// TestPermissionCatalogCoversOrchestrationKeys pins the install-time gate:
// the three new keys must pass permission.Valid or orchestrator plugins
// cannot install.
func TestPermissionCatalogCoversOrchestrationKeys(t *testing.T) {
	keys, err := permission.Valid([]string{"devices:read", "devices:write", "devices:virtual"})
	if err != nil {
		t.Fatalf("new keys rejected: %v", err)
	}
	if len(keys) != 3 {
		t.Fatalf("expected 3 keys, got %v", keys)
	}
}
