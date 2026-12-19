//go:build !needle_cgo

package ai

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/doimus/backend/internal/registry"
)

func containsStr(s, substr string) bool {
	return strings.Contains(s, substr)
}

// Tests ported from the earlier assistant plugin's command-policy suite
// All 14 original assertions are preserved in Go form.

func TestValidateAcceptsNormalLightCommand(t *testing.T) {
	cfg := Config{AllowSensitiveControl: false, AllowAllDevices: false}
	reg := &fakeRegistry{
		"lamp": {ID: "lamp", Name: "Living room lamp", Type: "light", Capabilities: []string{"on", "brightness"}},
	}

	v := Validate(Command{DeviceID: "lamp", State: map[string]interface{}{"on": true}}, cfg, reg)
	if !v.Ok {
		t.Fatalf("expected ok, got: %s", v.Reason)
	}
}

func TestValidateRefusesUnknownDevice(t *testing.T) {
	cfg := Config{AllowSensitiveControl: false, AllowAllDevices: false}
	reg := &fakeRegistry{
		"lamp": {ID: "lamp", Name: "Living room lamp", Type: "light", Capabilities: []string{"on"}},
	}

	v := Validate(Command{DeviceID: "nope", State: map[string]interface{}{"on": true}}, cfg, reg)
	if v.Ok {
		t.Fatal("expected refusal for unknown device")
	}
	if !containsStr(v.Reason, "unknown device") {
		t.Fatalf("expected 'unknown device' in reason, got: %s", v.Reason)
	}
}

func TestValidateLockDeniedByDefault(t *testing.T) {
	cfg := Config{AllowSensitiveControl: false}
	reg := &fakeRegistry{
		"front-door": {ID: "front-door", Name: "Front door", Type: "lock", Capabilities: []string{"on", "state"}},
	}

	v := Validate(Command{DeviceID: "front-door", State: map[string]interface{}{"on": true}}, cfg, reg)
	if v.Ok {
		t.Fatal("a lock must not be openable by default")
	}
	if !containsStr(v.Reason, "locks") {
		t.Fatalf("expected 'locks' in reason, got: %s", v.Reason)
	}

	allowed := Validate(Command{DeviceID: "front-door", State: map[string]interface{}{"on": true}}, Config{AllowSensitiveControl: true}, reg)
	if !allowed.Ok {
		t.Fatalf("allowed when opt-in: %s", allowed.Reason)
	}
}

func TestValidateHeaterDeniedByDefault(t *testing.T) {
	cfg := Config{AllowSensitiveControl: false}
	reg := &fakeRegistry{
		"heater": {ID: "heater", Name: "Heater", Type: "heater", Capabilities: []string{"on", "target_temp"}},
	}

	v := Validate(Command{DeviceID: "heater", State: map[string]interface{}{"on": true}}, cfg, reg)
	if v.Ok {
		t.Fatal("heating should be denied by default")
	}
}

func TestValidateNewSensitiveTypesDeniedByDefault(t *testing.T) {
	for _, typ := range []string{"water_heater", "alarm_panel", "siren", "valve", "garage_door", "vacuum"} {
		t.Run(typ, func(t *testing.T) {
			reg := &fakeRegistry{
				"dev": {ID: "dev", Name: "Device", Type: typ, Capabilities: []string{"on"}},
			}
			if v := Validate(Command{DeviceID: "dev", State: map[string]interface{}{"on": true}}, Config{}, reg); v.Ok {
				t.Fatalf("%s should be denied by default", typ)
			}
			if v := Validate(Command{DeviceID: "dev", State: map[string]interface{}{"on": true}}, Config{AllowSensitiveControl: true}, reg); !v.Ok {
				t.Fatalf("%s should be allowed with opt-in: %s", typ, v.Reason)
			}
		})
	}
}

// TestGuardTypeTablesOnlyUseRegistryTypes pins that every guarded type is a type
// a device can actually carry: a key outside registry.AllDeviceTypes is a guard
// that can never match, so it silently protects nothing (the old "alarm" and
// "garage" entries did exactly that).
func TestGuardTypeTablesOnlyUseRegistryTypes(t *testing.T) {
	known := make(map[string]bool, len(registry.AllDeviceTypes))
	for _, typ := range registry.AllDeviceTypes {
		known[string(typ)] = true
	}
	for _, table := range []struct {
		name  string
		types map[string]bool
	}{
		{"sensitivityTypes", sensitivityTypes},
		{"defaultControllableTypes", defaultControllableTypes},
	} {
		for typ := range table.types {
			if !known[typ] {
				t.Errorf("%s carries %q, which registry.AllDeviceTypes does not define", table.name, typ)
			}
		}
	}
}

func TestValidateNewDefaultTypesAllowed(t *testing.T) {
	for _, typ := range []string{"air_purifier", "humidifier", "appliance"} {
		t.Run(typ, func(t *testing.T) {
			reg := &fakeRegistry{
				"dev": {ID: "dev", Name: "Device", Type: typ, Capabilities: []string{"on"}},
			}
			if v := Validate(Command{DeviceID: "dev", State: map[string]interface{}{"on": true}}, Config{}, reg); !v.Ok {
				t.Fatalf("%s should be allowed by default: %s", typ, v.Reason)
			}
		})
	}
}

func TestValidateUnrecognizedDeviceTypeDenied(t *testing.T) {
	cfg := Config{AllowSensitiveControl: false, AllowAllDevices: false}
	reg := &fakeRegistry{
		"weird": {ID: "weird", Name: "Weird", Type: "quantum_relay", Capabilities: []string{"on"}},
	}

	v := Validate(Command{DeviceID: "weird", State: map[string]interface{}{"on": true}}, cfg, reg)
	if v.Ok {
		t.Fatal("an unknown type should be refused by default")
	}

	relaxed := Validate(Command{DeviceID: "weird", State: map[string]interface{}{"on": true}}, Config{AllowAllDevices: true}, reg)
	if !relaxed.Ok {
		t.Fatalf("allowed with allowAllDevices: %s", relaxed.Reason)
	}
}

func TestValidateCapabilityNotDeclared(t *testing.T) {
	cfg := Config{AllowSensitiveControl: true, AllowAllDevices: true}
	reg := &fakeRegistry{
		"lamp": {ID: "lamp", Name: "Living room lamp", Type: "light", Capabilities: []string{"on", "brightness"}},
	}

	v := Validate(Command{DeviceID: "lamp", State: map[string]interface{}{"evil": 1}}, cfg, reg)
	if v.Ok {
		t.Fatal("should refuse a capability the device never declared")
	}
	if !containsStr(v.Reason, "capability") {
		t.Fatalf("expected 'capability' in reason, got: %s", v.Reason)
	}
}

func TestValidateReadOnlyCapability(t *testing.T) {
	cfg := Config{AllowSensitiveControl: true, AllowAllDevices: true}
	reg := &fakeRegistry{
		"temp-sensor": {ID: "temp-sensor", Name: "Temp", Type: "sensor", Capabilities: []string{"temperature"}},
	}

	v := Validate(Command{DeviceID: "temp-sensor", State: map[string]interface{}{"temperature": 99}}, cfg, reg)
	if v.Ok {
		t.Fatal("sensor readings must not be writable")
	}
	if !containsStr(v.Reason, "read-only") {
		t.Fatalf("expected 'read-only' in reason, got: %s", v.Reason)
	}
}

func TestValidateSensorCannotBeActuated(t *testing.T) {
	cfg := Config{AllowSensitiveControl: true, AllowAllDevices: true}
	reg := &fakeRegistry{
		"temp-sensor": {ID: "temp-sensor", Name: "Temp", Type: "sensor", Capabilities: []string{"temperature"}},
	}

	v := Validate(Command{DeviceID: "temp-sensor", State: map[string]interface{}{"on": true}}, cfg, reg)
	if v.Ok {
		t.Fatal("cannot actuate a sensor even with all-device access")
	}
}

func TestValidateSelfCommandBlock(t *testing.T) {
	cfg := Config{AllowSensitiveControl: true, AllowAllDevices: true}
	reg := &fakeRegistry{
		"ai-assistant-virtual": {ID: "ai-assistant-virtual", Name: "AI Assistant", Type: "ai_assistant", Capabilities: []string{"on", "voice"}},
	}

	v := Validate(Command{DeviceID: "ai-assistant-virtual", State: map[string]interface{}{"on": false}}, cfg, reg)
	if v.Ok {
		t.Fatal("assistant cannot command itself")
	}
	if !containsStr(v.Reason, "itself") {
		t.Fatalf("expected 'itself' in reason, got: %s", v.Reason)
	}
}

func TestValidateNonPrimitiveValues(t *testing.T) {
	cfg := Config{AllowSensitiveControl: true, AllowAllDevices: true}
	reg := &fakeRegistry{
		"lamp": {ID: "lamp", Name: "Living room lamp", Type: "light", Capabilities: []string{"on", "brightness"}},
	}

	// Object value
	v := Validate(Command{DeviceID: "lamp", State: map[string]interface{}{"on": map[string]interface{}{"$ne": nil}}}, cfg, reg)
	if v.Ok {
		t.Fatal("should refuse non-primitive values")
	}
	if !containsStr(v.Reason, "primitive") {
		t.Fatalf("expected 'primitive' in reason, got: %s", v.Reason)
	}
}

func TestValidateMissingState(t *testing.T) {
	cfg := Config{AllowSensitiveControl: true, AllowAllDevices: true}
	reg := &fakeRegistry{
		"lamp": {ID: "lamp", Name: "Living room lamp", Type: "light", Capabilities: []string{"on"}},
	}

	tests := []struct {
		name   string
		state  map[string]interface{}
		wantOk bool
	}{
		{"empty state", make(map[string]interface{}), false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd := Command{DeviceID: "lamp", State: tt.state}
			v := Validate(cmd, cfg, reg)
			if v.Ok != tt.wantOk {
				t.Errorf("expected Ok=%v, got Ok=%v (%s)", tt.wantOk, v.Ok, v.Reason)
			}
		})
	}
}

func TestNormalizeKey(t *testing.T) {
	tests := []struct {
		input  string
		output string
	}{
		{"On", "on"},
		{"Brightness", "brightness"},
		{"TARGET_TEMP", "target_temp"},
		{"battery_low", "battery_low"},
		{"Some_Cap_With_Underscores", "some_cap_with_underscores"},
	}

	for _, tt := range tests {
		result := normKey(tt.input)
		if result != tt.output {
			t.Errorf("normKey(%q) = %q, want %q", tt.input, result, tt.output)
		}
	}
}

func TestIsComplex(t *testing.T) {
	tests := []struct {
		name    string
		value   interface{}
		wantNil bool // nil means complex
	}{
		{"nil", nil, false}, // nil IS complex (guarded against)
		{"string", "hello", false},
		{"int", 42, false},
		{"float", 3.14, false},
		{"bool", true, false},
		{"map", map[string]interface{}{"key": "val"}, true},
		{"slice", []interface{}{"a", "b"}, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := isComplex(tt.value)
			if got != tt.wantNil {
				t.Errorf("isComplex(%v) = %v, want %v", tt.value, got, tt.wantNil)
			}
		})
	}
}

func TestFormatResponse(t *testing.T) {
	intent := Intent{
		FunctionCalls: []FunctionCall{{Name: "lamp_on", Arguments: map[string]interface{}{"on": true}}},
		Reasoning:     "Turned off the living room light.",
	}
	resp := formatResponse(intent)
	if resp != "Turned off the living room light." {
		t.Errorf("formatResponse = %q, want reasoning text", resp)
	}
}

func TestFormatConfirmation(t *testing.T) {
	intent := Intent{
		FunctionCalls: []FunctionCall{
			{Name: "lamp1_on", Arguments: map[string]interface{}{"on": true}},
			{Name: "lamp2_on", Arguments: map[string]interface{}{"on": true}},
		},
	}
	resp := formatConfirmation(intent)
	if !containsStr(resp, "Confirm?") {
		t.Errorf("expected confirmation prompt, got: %s", resp)
	}
	if !containsStr(resp, "lamp1_on") {
		t.Errorf("expected action names in confirmation, got: %s", resp)
	}
}

func TestBuildToolSet(t *testing.T) {
	devices := []*DeviceEntry{
		{ID: "lamp", Name: "Bedside lamp", Type: "light", Capabilities: []string{"on", "brightness"}},
		{ID: "thermo", Name: "Thermostat", Type: "thermostat", Capabilities: []string{"on", "target_temp"}},
		{ID: "fan", Name: "Ceiling fan", Type: "fan", Capabilities: []string{"on", "speed"}},
	}

	// Fixed small set regardless of fleet size: 5 control/read + 1 generic.
	tools := BuildToolSet(devices)
	if len(tools) != 6 {
		t.Fatalf("expected 6 tools (fixed set + set_extra), got %d", len(tools))
	}

	big := make([]*DeviceEntry, 0, 100)
	for i := 0; i < 100; i++ {
		big = append(big, &DeviceEntry{
			ID:           fmt.Sprintf("dev-%d", i),
			Name:         fmt.Sprintf("Device %d", i),
			Type:         "light",
			Capabilities: []string{"on", "brightness"},
		})
	}
	if got := len(BuildToolSet(big)); got != 5 {
		t.Fatalf("100 devices must still yield 5 tools, got %d", got)
	}

	byName := map[string]ToolDef{}
	for _, tool := range tools {
		byName[tool.Name] = tool
		if tool.Name == "" {
			t.Error("tool name must not be empty")
		}
		if tool.Description == "" {
			t.Error("tool description must not be empty")
		}
		if tool.Parameters["type"] != "object" {
			t.Errorf("%s parameters type = %v, want object", tool.Name, tool.Parameters["type"])
		}
	}

	for _, want := range []string{"set_power", "set_brightness", "set_position", "set_temperature", "get_state", "set_extra"} {
		if _, ok := byName[want]; !ok {
			t.Fatalf("expected tool %q in fixed set", want)
		}
	}

	// set_extra must enumerate only the non-dedicated writable capabilities.
	props, ok := byName["set_extra"].Parameters["properties"].(map[string]interface{})
	if !ok {
		t.Fatal("set_extra is missing properties")
	}
	capSchema, ok := props["capability"].(map[string]interface{})
	if !ok {
		t.Fatal("set_extra is missing capability schema")
	}
	enum, ok := capSchema["enum"].([]string)
	if !ok {
		t.Fatal("set_extra capability must be a string enum")
	}
	if len(enum) != 1 || enum[0] != "speed" {
		t.Fatalf("set_extra enum = %v, want [speed]", enum)
	}

	encoded, err := json.Marshal(tools)
	if err != nil {
		t.Fatal(err)
	}
	var native []map[string]interface{}
	if err := json.Unmarshal(encoded, &native); err != nil {
		t.Fatal(err)
	}
	if _, ok := native[0]["device_id"]; ok {
		t.Fatal("internal device metadata must not be exposed in the model tool schema")
	}
	if _, ok := native[0]["parameters"].(map[string]interface{}); !ok {
		t.Fatal("tool parameters must be a JSON Schema object")
	}

	// Tool JSON must stay far below the model static-prefix budget.
	const budget = 100 * 1024 // 100 KiB worst case incl. device summary for 200 devices
	many := make([]*DeviceEntry, 0, 200)
	for i := 0; i < 200; i++ {
		many = append(many, &DeviceEntry{
			ID:           fmt.Sprintf("dev-%03d", i),
			Name:         fmt.Sprintf("Device %d", i),
			Type:         "light",
			Capabilities: []string{"on", "brightness", "target_temp", "position", "speed", "color_temp"},
		})
	}
	schemaBytes, err := json.Marshal(BuildToolSet(many))
	if err != nil {
		t.Fatal(err)
	}
	total := len(schemaBytes) + len(deviceSummary(many))
	if total > budget {
		t.Fatalf("static prefix = %d bytes, want under %d", total, budget)
	}
}

func TestTranslateToCmdGenericTools(t *testing.T) {
	lamp := &DeviceEntry{
		ID:           "living_room-lamp",
		Name:         "Living room lamp",
		Type:         "light",
		Capabilities: []string{"on", "brightness"},
	}
	thermo := &DeviceEntry{
		ID:           "thermo",
		Name:         "Thermostat",
		Type:         "thermostat",
		Capabilities: []string{"on", "target_temp"},
	}
	devices := []*DeviceEntry{lamp, thermo}

	cmd := translateToCmd(FunctionCall{
		Name:      "set_power",
		Arguments: map[string]interface{}{"device": "Living room lamp", "action": "on"},
	}, devices)
	if cmd.DeviceID != lamp.ID {
		t.Fatalf("device ID = %q, want %q", cmd.DeviceID, lamp.ID)
	}
	if cmd.State["on"] != true {
		t.Fatalf("state = %#v, want on=true", cmd.State)
	}

	cmd = translateToCmd(FunctionCall{
		Name:      "set_brightness",
		Arguments: map[string]interface{}{"device": "living_room-lamp", "brightness": float64(30)},
	}, devices)
	if cmd.DeviceID != lamp.ID {
		t.Fatalf("device ID = %q, want %q", cmd.DeviceID, lamp.ID)
	}
	if cmd.State["brightness"] != float64(30) {
		t.Fatalf("state = %#v, want brightness 30", cmd.State)
	}

	cmd = translateToCmd(FunctionCall{
		Name:      "set_temperature",
		Arguments: map[string]interface{}{"device": "thermo", "temperature": float64(22)},
	}, devices)
	if cmd.DeviceID != thermo.ID {
		t.Fatalf("device ID = %q, want %q", cmd.DeviceID, thermo.ID)
	}
	if cmd.State["target_temp"] != float64(22) {
		t.Fatalf("state = %#v, want target_temp 22", cmd.State)
	}

	// Unknown device names must not resolve to a real device.
	cmd = translateToCmd(FunctionCall{
		Name:      "set_power",
		Arguments: map[string]interface{}{"device": "nope", "action": "on"},
	}, devices)
	if cmd.DeviceID == lamp.ID || cmd.DeviceID == thermo.ID {
		t.Fatalf("unknown device resolved to %q, want passthrough", cmd.DeviceID)
	}
}

func TestExecuteWeatherQuestion(t *testing.T) {
	weather := &DeviceEntry{
		ID:   "weather-core",
		Name: "Weather",
		Type: "sensor",
		Capabilities: []string{
			"temperature", "humidity", "condition", "feels_like",
		},
		State: map[string]interface{}{
			"temperature": float64(14.4),
			"condition":   "few clouds",
			"feels_like":  float64(12.1),
			"humidity":    float64(71),
		},
	}
	lamp := &DeviceEntry{
		ID:           "lamp",
		Name:         "Living room lamp",
		Type:         "light",
		Capabilities: []string{"on"},
		State:        map[string]interface{}{"on": false},
	}
	devices := []*DeviceEntry{weather, lamp}

	engine := New(Config{}, nil)
	engine.SetClient(NewClientMock())

	result := engine.Execute("what's the weather like", devices)
	if result.Error != "" {
		t.Fatalf("unexpected error: %s", result.Error)
	}
	if len(result.Actions) != 0 {
		t.Fatalf("weather question must not write device state, got %d actions", len(result.Actions))
	}
	for _, want := range []string{"14.4°C", "few clouds"} {
		if !containsStr(result.Response, want) {
			t.Fatalf("response %q missing %q", result.Response, want)
		}
	}

	// Unknown sensor still refuses cleanly instead of inventing readings.
	result = engine.Execute("what's the weather on Mars", devices)
	if result.Error != "" {
		t.Fatalf("unexpected error: %s", result.Error)
	}
	if len(result.Actions) != 0 {
		t.Fatalf("unknown device must not write state, got %d actions", len(result.Actions))
	}
}

// fakeRegistry implements Devices for testing.
type fakeRegistry map[string]*DeviceEntry

func (f fakeRegistry) Get(id string) (*DeviceEntry, bool) {
	d, ok := f[id]
	return d, ok
}

func (f fakeRegistry) List() []*DeviceEntry {
	result := make([]*DeviceEntry, 0, len(f))
	for _, d := range f {
		result = append(result, d)
	}
	return result
}
