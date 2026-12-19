package api

import (
	"net/http"
	"testing"
)

// A metadata/type-only trigger (no device_id) must now save, so the "Water
// Plants When Dry" template works.
func TestCreateAutomation_MetadataTriggerSaves(t *testing.T) {
	eng, reg := newTestEngine(t)
	app := automationApp(eng, reg)

	body := map[string]any{
		"name":    "Water Plants When Dry",
		"enabled": true,
		"when": map[string]any{
			"type":        "device_state",
			"device_type": "humidity_sensor",
			"key":         "humidity",
			"change":      "below",
			"value":       30.0,
			"match_meta":  map[string]any{"zone": "plant"},
		},
		"then": []any{
			map[string]any{"device_type": "valve", "state": map[string]any{"on": true}},
		},
	}

	resp := doRequest(t, app, http.MethodPost, "/automations", body)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("status: got %d want 201", resp.StatusCode)
	}
}

// notify + wait actions need no device target.
func TestCreateAutomation_NotifyAndWaitActions(t *testing.T) {
	eng, reg := newTestEngine(t)
	app := automationApp(eng, reg)

	body := map[string]any{
		"name":    "Notify me",
		"enabled": true,
		"when":    map[string]any{"type": "time", "time": "22:00"},
		"then": []any{
			map[string]any{"type": "notify", "notify": map[string]any{"title": "Heads up", "body": "It is 22:00"}},
			map[string]any{"type": "wait", "wait": map[string]any{"seconds": 15}},
		},
	}

	resp := doRequest(t, app, http.MethodPost, "/automations", body)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("status: got %d want 201", resp.StatusCode)
	}
}

// A time condition is rejected: time is a trigger, not a condition.
func TestCreateAutomation_TimeConditionRejected(t *testing.T) {
	eng, reg := newTestEngine(t)
	app := automationApp(eng, reg)

	body := map[string]any{
		"name":    "Bad condition",
		"enabled": true,
		"when": map[string]any{
			"type":        "device_state",
			"device_type": "motion_sensor",
			"key":         "motion",
			"change":      "becomes",
			"value":       true,
		},
		"conditions": []any{
			map[string]any{"type": "time", "time": "22:00"},
		},
		"then": []any{
			map[string]any{"device_type": "light", "state": map[string]any{"on": false}},
		},
	}

	resp := doRequest(t, app, http.MethodPost, "/automations", body)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status: got %d want 400 for a time condition", resp.StatusCode)
	}
}

// A notify action missing its payload is still valid (title falls back to the name).
func TestCreateAutomation_NotifyWithoutPayload(t *testing.T) {
	eng, reg := newTestEngine(t)
	app := automationApp(eng, reg)

	body := map[string]any{
		"name":    "Bare notify",
		"enabled": true,
		"when":    map[string]any{"type": "time", "time": "07:00"},
		"then":    []any{map[string]any{"type": "notify"}},
	}

	resp := doRequest(t, app, http.MethodPost, "/automations", body)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("status: got %d want 201", resp.StatusCode)
	}
}

// A report_state action targets no device, so it needs no device_ids or state —
// only a key/value pair to scan for.
func TestCreateAutomation_ReportStateAction(t *testing.T) {
	eng, reg := newTestEngine(t)
	app := automationApp(eng, reg)

	body := map[string]any{
		"name":    "Night Check",
		"enabled": true,
		"when":    map[string]any{"type": "time", "time": "23:00"},
		"then": []any{
			map[string]any{
				"type":   "report_state",
				"report": map[string]any{"key": "contact", "value": true},
			},
		},
	}

	resp := doRequest(t, app, http.MethodPost, "/automations", body)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("status: got %d want 201", resp.StatusCode)
	}
}

// A report_state action without a key or value has nothing to scan for.
func TestCreateAutomation_ReportStateMissingFields(t *testing.T) {
	tests := []struct {
		name   string
		report map[string]any
	}{
		{"no payload", nil},
		{"empty key", map[string]any{"key": "", "value": true}},
		{"no value", map[string]any{"key": "contact"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			eng, reg := newTestEngine(t)
			app := automationApp(eng, reg)

			action := map[string]any{"type": "report_state"}
			if tt.report != nil {
				action["report"] = tt.report
			}
			body := map[string]any{
				"name":    "Night Check",
				"enabled": true,
				"when":    map[string]any{"type": "time", "time": "23:00"},
				"then":    []any{action},
			}

			resp := doRequest(t, app, http.MethodPost, "/automations", body)
			if resp.StatusCode != http.StatusBadRequest {
				t.Errorf("status: got %d want 400", resp.StatusCode)
			}
		})
	}
}
