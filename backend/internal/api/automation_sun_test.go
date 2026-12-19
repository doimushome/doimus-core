package api

import (
	"net/http"
	"testing"
)

// A sunrise/sunset trigger (with an optional offset) must save.
func TestCreateAutomation_SunTriggerSaves(t *testing.T) {
	eng, reg := newTestEngine(t)
	app := automationApp(eng, reg)

	body := map[string]any{
		"name":    "Close blinds at sunset",
		"enabled": true,
		"when":    map[string]any{"type": "sunset", "offset_minutes": -30},
		"then": []any{
			map[string]any{"device_type": "blind", "state": map[string]any{"position": 0}},
		},
	}

	resp := doRequest(t, app, http.MethodPost, "/automations", body)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("status: got %d want 201", resp.StatusCode)
	}
}

// An unknown trigger type is still rejected.
func TestCreateAutomation_UnknownTriggerRejected(t *testing.T) {
	eng, reg := newTestEngine(t)
	app := automationApp(eng, reg)

	body := map[string]any{
		"name":    "Nope",
		"enabled": true,
		"when":    map[string]any{"type": "moonrise"},
		"then":    []any{map[string]any{"device_type": "light", "state": map[string]any{"on": true}}},
	}

	resp := doRequest(t, app, http.MethodPost, "/automations", body)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status: got %d want 400", resp.StatusCode)
	}
}
