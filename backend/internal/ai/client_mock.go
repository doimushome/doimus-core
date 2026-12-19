//go:build !needle_cgo

package ai

import (
	"fmt"
	"strings"
)

// ClientMock is a needle-free implementation for testing and environments
// where the Needle C library isn't compiled in yet. It returns deterministic
// mock responses based on simple keyword matching against user input.

type ClientMock struct {
	latencyMs int // simulated latency in milliseconds
}

func NewClientMock() *ClientMock {
	return &ClientMock{latencyMs: 50}
}

func DefaultClient(_ string) (ClientInterface, error) {
	return NewClientMock(), nil
}

func (m *ClientMock) Complete(text string, tools []ToolDef, context string) (*Response, error) {
	text = strings.ToLower(text)

	fc := matchIntent(text, tools, context)
	if fc != nil {
		return &Response{
			Success:       true,
			Type:          "call",
			FunctionCalls: []FunctionCall{*fc},
			Confidence:    0.85 + randomFloat(0.1), // 0.85–0.95
			Reasoning:     fmt.Sprintf("matched intent '%s' from user text", fc.Name),
		}, nil
	}

	return &Response{
		Success:    true,
		Type:       "call",
		Confidence: 0.05, // below threshold — nothing actionable
		Reasoning:  "no clear device action found",
	}, nil
}

func (m *ClientMock) Close() {}

func matchIntent(text string, tools []ToolDef, context string) *FunctionCall {
	// Simple keyword-based mock matching — realistic enough for test coverage.
	supported := map[string]bool{}
	for _, tool := range tools {
		supported[tool.Name] = true
	}
	device := guessDevice(text, context)
	if device == "" {
		// Question-style input names no device yet: default to the weather
		// sensor so read-path tests exercise get_state end to end.
		if supported["get_state"] && (strings.Contains(text, "weather") || strings.Contains(text, "outside") ||
			strings.Contains(text, "forecast") || strings.Contains(text, "rain") || strings.Contains(text, "cloud")) {
			if dev := matchContextDevice("weather", context); dev != "" {
				return &FunctionCall{Name: "get_state", Arguments: map[string]interface{}{"device": dev}}
			}
		}
		return nil
	}

	if supported["get_state"] && (strings.Contains(text, "weather") || strings.Contains(text, "what's") ||
		strings.Contains(text, "what is") || strings.Contains(text, "how is") || strings.Contains(text, "how warm") ||
		strings.Contains(text, "how cold") || strings.Contains(text, "humidity")) {
		return &FunctionCall{Name: "get_state", Arguments: map[string]interface{}{"device": device}}
	}

	switch {
	case strings.Contains(text, "turn on") || strings.Contains(text, "switch on"):
		if supported["set_power"] {
			return &FunctionCall{Name: "set_power", Arguments: map[string]interface{}{"device": device, "action": "on"}}
		}
	case strings.Contains(text, "turn off") || strings.Contains(text, "shut down") || strings.Contains(text, "disable") || strings.Contains(text, "switch off"):
		if supported["set_power"] {
			return &FunctionCall{Name: "set_power", Arguments: map[string]interface{}{"device": device, "action": "off"}}
		}
	case strings.Contains(text, "brighter") || strings.Contains(text, "brighten") || strings.Contains(text, "increase brightness"):
		if supported["set_brightness"] {
			return &FunctionCall{Name: "set_brightness", Arguments: map[string]interface{}{"device": device, "brightness": 70}}
		}
	case strings.Contains(text, "dimmer") || strings.Contains(text, "dim"):
		if supported["set_brightness"] {
			return &FunctionCall{Name: "set_brightness", Arguments: map[string]interface{}{"device": device, "brightness": 30}}
		}
	case strings.Contains(text, "temperature") || strings.Contains(text, "warm") || strings.Contains(text, "cool") || strings.Contains(text, "degrees"):
		if supported["set_temperature"] {
			return &FunctionCall{Name: "set_temperature", Arguments: map[string]interface{}{"device": device, "temperature": 22}}
		}
	case strings.Contains(text, "close"):
		if supported["set_position"] {
			return &FunctionCall{Name: "set_position", Arguments: map[string]interface{}{"device": device, "position": 100}}
		}
	case strings.Contains(text, "open"):
		if supported["set_position"] {
			return &FunctionCall{Name: "set_position", Arguments: map[string]interface{}{"device": device, "position": 0}}
		}
	case strings.Contains(text, "fan") || strings.Contains(text, "speed"):
		if supported["set_extra"] {
			return &FunctionCall{Name: "set_extra", Arguments: map[string]interface{}{"device": device, "capability": "speed", "value": "medium"}}
		}
	}
	return nil
}

func guessDevice(text string, context string) string {
	text = strings.ToLower(text)
	for _, cand := range []string{"weather", "lamp", "light", "thermostat", "air conditioner", "water heater", "ac", "fan", "blind", "desk", "living room", "bedside", "garage"} {
		if strings.Contains(text, cand) {
			if dev := matchContextDevice(cand, context); dev != "" {
				return dev
			}
			return cand
		}
	}
	return ""
}

// matchContextDevice maps a mock keyword back to a device entry carried in
// the context summary, so the mock returns real device names or IDs like the
// model would.
func matchContextDevice(keyword string, context string) string {
	kw := strings.ToLower(keyword)
	best := ""
	for _, line := range strings.Split(context, "\n") {
		trimmed := strings.TrimSpace(line)
		if len(trimmed) < 2 || trimmed[0] != '-' {
			continue
		}
		fields := strings.Split(trimmed[1:], "|")
		if len(fields) < 2 {
			continue
		}
		name := strings.TrimSpace(fields[0])
		id := strings.TrimSpace(fields[1])
		if strings.Contains(strings.ToLower(name), kw) || strings.Contains(strings.ToLower(id), kw) ||
			strings.Contains(strings.ToLower(keyword), strings.ToLower(name)) || strings.Contains(keyword, id) {
			if name != "" {
				return name
			}
			return id
		}
		if best == "" && name != "" {
			best = name
		}
	}
	return best
}

// Deterministic but varies per call so tests get non-trivial confidence values.
var mockCounter uint64 = 0

func randomFloat(max float64) float64 {
	mockCounter++
	return (float64(mockCounter%10) / 10.0) * max
}
