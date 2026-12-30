package plugin

import (
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/doimus/backend/internal/registry"
)

func nextOutgoing(t *testing.T, out chan []byte) outgoingMessage {
	t.Helper()
	select {
	case raw := <-out:
		var msg outgoingMessage
		if err := json.Unmarshal(raw, &msg); err != nil {
			t.Fatalf("unmarshal outgoing message: %v", err)
		}
		return msg
	case <-time.After(time.Second):
		t.Fatal("no outgoing message")
	}
	return outgoingMessage{}
}

func liveConfigManager(t *testing.T, pluginID string, sb *Sandbox) *Manager {
	t.Helper()
	store := newTestStore(t)
	reg, err := registry.NewRegistry(store)
	if err != nil {
		t.Fatalf("new registry: %v", err)
	}
	if err := reg.Save(&registry.Device{
		ID: "bulb-1", Name: "Bulb", Type: registry.TypeLight, Room: "Kitchen",
		Capabilities: []string{"on"},
	}); err != nil {
		t.Fatalf("save device: %v", err)
	}
	if err := store.SavePluginRow(registry.PluginRow{
		ID:          pluginID,
		PackageName: "doimus-live-config",
		DisplayName: "Live Config",
		Version:     "1.0.0",
		Status:      "running",
		Config:      mustMarshal(t, map[string]any{"target": 21}),
		CreatedAt:   time.Now(),
	}); err != nil {
		t.Fatalf("SavePluginRow: %v", err)
	}
	return &Manager{
		plugins: map[string]*Plugin{
			pluginID: {
				ID:          pluginID,
				PackageName: "doimus-live-config",
				DisplayName: "Live Config",
				Version:     "1.0.0",
				Status:      "running",
				Config:      map[string]any{"target": 21},
			},
		},
		sandboxes:  map[string]*Sandbox{pluginID: sb},
		store:      store,
		reg:        reg,
		hub:        mockHub{},
		nodePath:   "node",
		installDir: t.TempDir(),
		log:        slog.New(slog.DiscardHandler),
	}
}

// A live config push must replay the device graph on the same FIFO stream right
// behind set_config: a plugin that resets its runtime in setConfig() would
// otherwise still have an empty device mirror when the config test action
// arrives immediately after the save.
func TestUpdateConfigReplaysDeviceSnapshot(t *testing.T) {
	const pluginID = "live-config-plugin"

	out := make(chan []byte, 8)
	sb := &Sandbox{cfg: SandboxConfig{PluginID: pluginID, Log: slog.New(slog.DiscardHandler)}}
	sb.setHost(&Host{writeCh: out})
	sb.eventSubscribed = true
	m := liveConfigManager(t, pluginID, sb)

	if _, err := m.UpdateConfig(pluginID, map[string]any{"target": 22}); err != nil {
		t.Fatalf("UpdateConfig: %v", err)
	}

	first := nextOutgoing(t, out)
	if first.Type != "set_config" {
		t.Fatalf("first message type = %q; want set_config", first.Type)
	}
	second := nextOutgoing(t, out)
	if second.Type != "device_snapshot" {
		t.Fatalf("second message type = %q; want device_snapshot", second.Type)
	}
	if !strings.Contains(string(second.Devices), "bulb-1") {
		t.Fatalf("snapshot payload missing the device graph: %s", second.Devices)
	}
}

// A plugin that never subscribed to device events must not receive the graph.
func TestUpdateConfigSkipsSnapshotForNonSubscriber(t *testing.T) {
	const pluginID = "non-subscriber"

	out := make(chan []byte, 8)
	sb := &Sandbox{cfg: SandboxConfig{PluginID: pluginID, Log: slog.New(slog.DiscardHandler)}}
	sb.setHost(&Host{writeCh: out})
	m := liveConfigManager(t, pluginID, sb)

	if _, err := m.UpdateConfig(pluginID, map[string]any{"target": 22}); err != nil {
		t.Fatalf("UpdateConfig: %v", err)
	}

	first := nextOutgoing(t, out)
	if first.Type != "set_config" {
		t.Fatalf("first message type = %q; want set_config", first.Type)
	}
	select {
	case raw := <-out:
		t.Fatalf("unexpected extra message for a non-subscriber: %s", raw)
	case <-time.After(50 * time.Millisecond):
	}
}
