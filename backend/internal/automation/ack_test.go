package automation

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/doimus/backend/internal/registry"
)

// ackForwarder implements the optional synchronous command result interface.
type ackForwarder struct {
	err       error
	broadcast map[string]map[string]any
}

func (f *ackForwarder) SetValueToDevice(string, string, any) {}
func (f *ackForwarder) BroadcastHubDeviceState(deviceID string, state map[string]any) {
	if f.broadcast == nil {
		f.broadcast = make(map[string]map[string]any)
	}
	f.broadcast[deviceID] = state
}
func (f *ackForwarder) SetValueToDeviceResult(_ context.Context, _, _ string, _ any) error {
	return f.err
}

// A command the plugin rejects must surface as an automation error instead of
// being silently dropped after the cache write.
func TestExecuteSetDevice_SurfacesRejectedCommand(t *testing.T) {
	eng, _, hub, reg := newTestEngine(t)
	if err := reg.Save(&registry.Device{
		ID: "light-1", Name: "Lamp", Type: "light",
		Capabilities: []string{"on"}, State: map[string]any{"on": false},
	}); err != nil {
		t.Fatalf("save device: %v", err)
	}
	fwd := &ackForwarder{err: errors.New("plugin rejected command")}
	eng.SetCommandForwarder(fwd)

	rule := sampleRule("lamp on")
	action := rule.Then[0]
	err := eng.executeSetDevice(context.Background(), rule, 0, action)
	if err == nil || !strings.Contains(err.Error(), "plugin rejected command") {
		t.Fatalf("executeSetDevice error = %v; want the plugin rejection", err)
	}
	if !hub.received("automation_error") {
		t.Error("automation_error event was not broadcast")
	}
	if d, _ := reg.GetByID("light-1"); d == nil || d.State["on"] != true {
		t.Errorf("cached state not updated: %+v", d)
	}
}

func TestExecuteSetDevice_AcknowledgedCommandSucceeds(t *testing.T) {
	eng, _, hub, reg := newTestEngine(t)
	if err := reg.Save(&registry.Device{
		ID: "light-1", Name: "Lamp", Type: "light",
		Capabilities: []string{"on"}, State: map[string]any{"on": false},
	}); err != nil {
		t.Fatalf("save device: %v", err)
	}
	fwd := &ackForwarder{}
	eng.SetCommandForwarder(fwd)

	rule := sampleRule("lamp on")
	if err := eng.executeSetDevice(context.Background(), rule, 0, rule.Then[0]); err != nil {
		t.Fatalf("executeSetDevice: %v", err)
	}
	if hub.received("automation_error") {
		t.Error("unexpected automation_error for an acknowledged command")
	}
	if fwd.broadcast["light-1"] == nil {
		t.Error("hub device state was not broadcast to orchestrators")
	}
}
