//go:build needle_cgo_integration

package ai

import (
	"path/filepath"
	"testing"
	"time"
)

// TestIntegrationNeedleEngine verifies end-to-end classification with the real
// Needle client. It requires the Cactus runtime in /opt/cactus/lib and downloads
// the model if it is not already cached.
func TestIntegrationNeedleEngine(t *testing.T) {
	client, err := NewClient(filepath.Join(t.TempDir(), "needle3.cact"))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	devices := []*DeviceEntry{
		{ID: "lamp", Name: "Living room lamp", Type: "light", Capabilities: []string{"on", "brightness"}, State: map[string]interface{}{"on": false}},
		{ID: "thermo", Name: "Thermostat", Type: "thermostat", Capabilities: []string{"on", "target_temp"}, State: map[string]interface{}{"target_temp": 20}},
		{ID: "ac", Name: "Air conditioner", Type: "air_conditioner", Capabilities: []string{"on", "target_temp"}, State: map[string]interface{}{"target_temp": 24}},
		{ID: "heater", Name: "Water heater", Type: "water_heater", Capabilities: []string{"on", "target_temp"}, State: map[string]interface{}{"target_temp": 50}},
		{ID: "fan", Name: "Ceiling fan", Type: "fan", Capabilities: []string{"on", "speed"}, State: map[string]interface{}{"on": false}},
	}
	tools := BuildToolSet(devices)

	tests := []struct {
		name       string
		text       string
		wantAction bool
	}{
		{"turn on lamp", "turn on the living room light", true},
		{"dim brightness", "make the bedroom light dimmer", true},
		{"set temperature", "set thermostat to 22 degrees", true},
		{"set air conditioner temperature", "set the air conditioner to 22 degrees", true},
		{"not a command", "hello how are you today", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			started := time.Now()
			response, err := client.Complete(tt.text, tools, "")
			if err != nil {
				t.Fatalf("complete failed: %v", err)
			}
			t.Logf("elapsed=%s decode=%.0f tok/s peak RAM=%.0f MB conf=%.2f",
				time.Since(started).Round(time.Millisecond), response.DecodeTPS, response.PeakRAMMB, response.Confidence)
			if tt.wantAction && len(response.FunctionCalls) == 0 && len(response.SuppressedCalls) == 0 {
				t.Errorf("expected a function call for %q but got none (confidence=%.2f)", tt.text, response.Confidence)
			}
			if !tt.wantAction {
				// The model may still propose a get_state call for conversational
				// text. What matters is that the engine never writes state.
				engine := New(Config{}, nil)
				engine.SetClient(client)
				result := engine.Execute(tt.text, devices)
				if result.Applied || len(result.Actions) > 0 {
					t.Errorf("non-command %q produced writes: %+v", tt.text, result.Actions)
				}
			}
		})
	}

	// The raw model is only half the flow: verify a recognized command reaches
	// the guard layer and produces a real device action.
	engine := New(Config{}, nil)
	engine.SetClient(client)
	result := engine.Execute("turn on the living room lamp", devices)
	if !result.Applied || len(result.Actions) == 0 {
		t.Errorf("expected an applied command for a known device, got applied=%v actions=%d response=%q",
			result.Applied, len(result.Actions), result.Response)
	}
}
