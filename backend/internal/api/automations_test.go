package api

import (
"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/doimus/backend/internal/automation"
	"github.com/doimus/backend/internal/registry"
	"github.com/gofiber/fiber/v2"
	_ "github.com/mattn/go-sqlite3"
)

// ─── test helpers ─────────────────────────────────────────────────────────────

// newTestEngine creates an automation engine backed by in-memory SQLite.
// It uses a nop Hub so no WebSocket connections are needed.
func newTestEngine(t *testing.T) (*automation.Engine, *registry.Registry) {
	t.Helper()
	store, err := registry.NewStore(":memory:", "")
	if err != nil {
		t.Fatalf("registry.NewStore: %v", err)
	}
	reg, err := registry.NewRegistry(store)
	if err != nil {
		t.Fatalf("registry.NewRegistry: %v", err)
	}
	hub := NewHub(slog.New(slog.DiscardHandler))
	eng, err := automation.NewEngine(store, reg, hub, slog.New(slog.DiscardHandler), nil)
	if err != nil {
		t.Fatalf("automation.NewEngine: %v", err)
	}
	return eng, reg
}

// automationApp builds a Fiber app mounting the automations handler without JWT.
func automationApp(eng *automation.Engine, reg *registry.Registry) *fiber.App {
	app := fiber.New(fiber.Config{ErrorHandler: func(c *fiber.Ctx, err error) error {
		code := fiber.StatusInternalServerError
		if e, ok := err.(*fiber.Error); ok {
			code = e.Code
		}
		msg := err.Error()
		return c.Status(code).JSON(apiResponse{Error: &msg})
	}})

	ah := &automationsHandler{engine: eng, reg: reg, hub: NewHub(slog.New(slog.DiscardHandler))}
	app.Get("/automations", ah.listAutomations)
	app.Post("/automations", ah.createAutomation)
	app.Put("/automations/:id", ah.updateAutomation)
	app.Delete("/automations/:id", ah.deleteAutomation)
	app.Patch("/automations/:id/toggle", ah.toggleAutomation)
	app.Post("/automations/:id/trigger", ah.triggerAutomation)
	return app
}

// sampleRuleBody is a map that marshals into a valid v3 AutomationRule JSON body.
// Uses device_type instead of specific device_ids to avoid device ID validation.
func sampleRuleBody(name string) map[string]any {
	return map[string]any{
		"name":    name,
		"enabled": true,
		"when": map[string]any{
			"type": "time",
			"time": "08:00",
		},
		"then": []any{
			map[string]any{
				"device_type": "light",
				"state":       map[string]any{"on": true},
			},
		},
	}
}

// sampleTimeRuleBody is a map that marshals into a valid time-based v3 rule.
func sampleTimeRuleBody(name string) map[string]any {
	return map[string]any{
		"name":    name,
		"enabled": true,
		"when": map[string]any{
			"type": "time",
			"time": "08:00",
		},
		"then": []any{
			map[string]any{
				"device_type": "light",
				"state":       map[string]any{"on": true},
			},
		},
	}
}

// createRuleViaAPI posts a rule to the test app and returns the decoded response.
func createRuleViaAPI(t *testing.T, app *fiber.App, name string) map[string]any {
	t.Helper()
	resp := doRequest(t, app, http.MethodPost, "/automations", sampleRuleBody(name))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("createRuleViaAPI %q: status %d", name, resp.StatusCode)
	}
	return decodeBody(t, resp)
}

// extractID pulls the id string from a decoded apiResponse body.
func extractID(t *testing.T, body map[string]any) string {
	t.Helper()
	data, ok := body["data"].(map[string]any)
	if !ok {
		t.Fatalf("body[data] is not a map: %T", body["data"])
	}
	id, ok := data["id"].(string)
	if !ok || id == "" {
		t.Fatalf("expected non-empty string id, got %v", data["id"])
	}
	return id
}

// ─── GET /automations ─────────────────────────────────────────────────────────

func TestListAutomations_Empty(t *testing.T) {
	eng, reg := newTestEngine(t)
	app := automationApp(eng, reg)

	resp := doRequest(t, app, http.MethodGet, "/automations", nil)
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status: got %d want 200", resp.StatusCode)
	}
	body := decodeBody(t, resp)
	data, ok := body["data"].([]any)
	if !ok {
		t.Fatalf("expected data array, got %T", body["data"])
	}
	if len(data) != 0 {
		t.Errorf("expected empty list, got %d items", len(data))
	}
}

func TestListAutomations_ReturnsAll(t *testing.T) {
	eng, reg := newTestEngine(t)
	app := automationApp(eng, reg)

	for _, name := range []string{"Rule 1", "Rule 2", "Rule 3"} {
		createRuleViaAPI(t, app, name)
	}

	resp := doRequest(t, app, http.MethodGet, "/automations", nil)
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status: got %d want 200", resp.StatusCode)
	}
	body := decodeBody(t, resp)
	data := body["data"].([]any)
	if len(data) != 3 {
		t.Errorf("expected 3 rules, got %d", len(data))
	}
}

// ─── POST /automations ────────────────────────────────────────────────────────

func TestCreateAutomation_OK(t *testing.T) {
	eng, reg := newTestEngine(t)
	app := automationApp(eng, reg)

	body := createRuleViaAPI(t, app, "My Rule")
	id := extractID(t, body)

	data := body["data"].(map[string]any)
	if data["name"] != "My Rule" {
		t.Errorf("name: got %v want My Rule", data["name"])
	}
	if id == "" {
		t.Error("expected a non-empty ID to be assigned")
	}
	if data["enabled"] != true {
		t.Errorf("enabled: got %v want true", data["enabled"])
	}
}

func TestCreateAutomation_IDAssigned(t *testing.T) {
	eng, reg := newTestEngine(t)
	app := automationApp(eng, reg)

	// Even if we POST without an ID, one must be generated.
	resp := doRequest(t, app, http.MethodPost, "/automations", sampleRuleBody("Auto-ID"))
	if resp.StatusCode != http.StatusCreated {
		t.Errorf("status: got %d want 201", resp.StatusCode)
	}
	body := decodeBody(t, resp)
	id := extractID(t, body)
	if id == "" {
		t.Error("expected engine to assign a UUID, got empty")
	}
}

func TestCreateAutomation_InvalidBody(t *testing.T) {
	eng, reg := newTestEngine(t)
	app := automationApp(eng, reg)

	req := httptest.NewRequest(http.MethodPost, "/automations", nil)
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req, -1)
	if err != nil {
		t.Fatalf("app.Test: %v", err)
	}
	// Fiber body parser with no body returns an error.
	if resp.StatusCode == http.StatusCreated {
		t.Error("expected non-201 for missing/invalid body")
	}
}

// ─── PUT /automations/:id ─────────────────────────────────────────────────────

func TestUpdateAutomation_OK(t *testing.T) {
	eng, reg := newTestEngine(t)
	app := automationApp(eng, reg)

	createBody := createRuleViaAPI(t, app, "Original")
	id := extractID(t, createBody)

	updated := sampleRuleBody("Updated Name")
	resp := doRequest(t, app, http.MethodPut, "/automations/"+id, updated)
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status: got %d want 200", resp.StatusCode)
	}
	body := decodeBody(t, resp)
	data := body["data"].(map[string]any)
	if data["name"] != "Updated Name" {
		t.Errorf("name: got %v want Updated Name", data["name"])
	}
	if data["id"] != id {
		t.Errorf("id: got %v want %q", data["id"], id)
	}
}

func TestUpdateAutomation_NotFound(t *testing.T) {
	eng, reg := newTestEngine(t)
	app := automationApp(eng, reg)

	resp := doRequest(t, app, http.MethodPut, "/automations/ghost",
		sampleRuleBody("X"))
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("status: got %d want 404", resp.StatusCode)
	}
}

func TestUpdateAutomation_PreservesCreatedAt(t *testing.T) {
	eng, reg := newTestEngine(t)
	app := automationApp(eng, reg)

	createBody := createRuleViaAPI(t, app, "Original")
	id := extractID(t, createBody)
	origCreatedAt := createBody["data"].(map[string]any)["created_at"]

	resp := doRequest(t, app, http.MethodPut, "/automations/"+id, sampleRuleBody("Updated"))
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status: got %d want 200", resp.StatusCode)
	}
	body := decodeBody(t, resp)
	data := body["data"].(map[string]any)
	if data["created_at"] != origCreatedAt {
		t.Errorf("created_at changed: got %v want %v", data["created_at"], origCreatedAt)
	}
}

// ─── DELETE /automations/:id ──────────────────────────────────────────────────

func TestDeleteAutomation_OK(t *testing.T) {
	eng, reg := newTestEngine(t)
	app := automationApp(eng, reg)

	createBody := createRuleViaAPI(t, app, "To Delete")
	id := extractID(t, createBody)

	resp := doRequest(t, app, http.MethodDelete, "/automations/"+id, nil)
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status: got %d want 200", resp.StatusCode)
	}
	body := decodeBody(t, resp)
	data := body["data"].(map[string]any)
	if data["deleted"] != true {
		t.Errorf("deleted: got %v want true", data["deleted"])
	}
}

func TestDeleteAutomation_NotFound(t *testing.T) {
	eng, reg := newTestEngine(t)
	app := automationApp(eng, reg)

	resp := doRequest(t, app, http.MethodDelete, "/automations/ghost", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("status: got %d want 404", resp.StatusCode)
	}
}

func TestDeleteAutomation_RemovedFromList(t *testing.T) {
	eng, reg := newTestEngine(t)
	app := automationApp(eng, reg)

	createBody := createRuleViaAPI(t, app, "Ephemeral Rule")
	id := extractID(t, createBody)

	doRequest(t, app, http.MethodDelete, "/automations/"+id, nil)

	resp := doRequest(t, app, http.MethodGet, "/automations", nil)
	body := decodeBody(t, resp)
	data := body["data"].([]any)
	for _, item := range data {
		if m, ok := item.(map[string]any); ok {
			if m["id"] == id {
				t.Errorf("deleted rule %q still appears in list", id)
			}
		}
	}
}

// ─── PATCH /automations/:id/toggle ────────────────────────────────────────────

func TestToggleAutomation_OK(t *testing.T) {
	eng, reg := newTestEngine(t)
	app := automationApp(eng, reg)

	createBody := createRuleViaAPI(t, app, "Toggleable")
	id := extractID(t, createBody)

	// Initially enabled=true; toggle should set it to false.
	resp := doRequest(t, app, http.MethodPatch, "/automations/"+id+"/toggle", nil)
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status: got %d want 200", resp.StatusCode)
	}
	body := decodeBody(t, resp)
	data := body["data"].(map[string]any)
	if data["enabled"] != false {
		t.Errorf("enabled after first toggle: got %v want false", data["enabled"])
	}
}

func TestToggleAutomation_TwiceRestoresState(t *testing.T) {
	eng, reg := newTestEngine(t)
	app := automationApp(eng, reg)

	createBody := createRuleViaAPI(t, app, "Double Toggle")
	id := extractID(t, createBody)

	doRequest(t, app, http.MethodPatch, "/automations/"+id+"/toggle", nil)

	resp := doRequest(t, app, http.MethodPatch, "/automations/"+id+"/toggle", nil)
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status: got %d want 200", resp.StatusCode)
	}
	body := decodeBody(t, resp)
	data := body["data"].(map[string]any)
	if data["enabled"] != true {
		t.Errorf("enabled after second toggle: got %v want true", data["enabled"])
	}
}

func TestToggleAutomation_NotFound(t *testing.T) {
	eng, reg := newTestEngine(t)
	app := automationApp(eng, reg)

	resp := doRequest(t, app, http.MethodPatch, "/automations/ghost/toggle", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("status: got %d want 404", resp.StatusCode)
	}
}

// ─── Validation ───────────────────────────────────────────────────────────────

func TestCreateAutomation_InvalidWhenType(t *testing.T) {
	eng, reg := newTestEngine(t)
	app := automationApp(eng, reg)

	body := map[string]any{
		"name":    "Bad When",
		"enabled": true,
		"when": map[string]any{
			"type": "banana",
		},
		"then": []any{
			map[string]any{
				"device_ids": []string{"dev-1"},
				"state":      map[string]any{"on": true},
			},
		},
	}
	resp := doRequest(t, app, http.MethodPost, "/automations", body)
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status: got %d want 400 for invalid when type", resp.StatusCode)
	}
}

func TestCreateAutomation_BadTimeFormat(t *testing.T) {
	eng, reg := newTestEngine(t)
	app := automationApp(eng, reg)

	body := map[string]any{
		"name":    "Bad Time",
		"enabled": true,
		"when": map[string]any{
			"type": "time",
			"time": "not a time",
		},
		"then": []any{
			map[string]any{
				"device_ids": []string{"dev-1"},
				"state":      map[string]any{"on": true},
			},
		},
	}
	resp := doRequest(t, app, http.MethodPost, "/automations", body)
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status: got %d want 400 for invalid time format", resp.StatusCode)
	}
}

func TestCreateAutomation_InvalidTimezone(t *testing.T) {
	eng, reg := newTestEngine(t)
	app := automationApp(eng, reg)

	body := map[string]any{
		"name":    "Bad Timezone",
		"enabled": true,
		"when": map[string]any{
			"type":     "time",
			"time":     "17:25",
			"timezone": "Mars/Olympus",
		},
		"then": []any{
			map[string]any{
				"device_ids": []string{"dev-1"},
				"state":      map[string]any{"on": true},
			},
		},
	}
	resp := doRequest(t, app, http.MethodPost, "/automations", body)
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status: got %d want 400 for invalid timezone", resp.StatusCode)
	}
}

func TestCreateAutomation_MissingName(t *testing.T) {
	eng, reg := newTestEngine(t)
	app := automationApp(eng, reg)

	body := map[string]any{
		"enabled": true,
		"when": map[string]any{
			"type": "time",
			"time": "08:00",
		},
		"then": []any{
			map[string]any{
				"device_ids": []string{"dev-1"},
				"state":      map[string]any{"on": true},
			},
		},
	}
	resp := doRequest(t, app, http.MethodPost, "/automations", body)
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status: got %d want 400 for missing name", resp.StatusCode)
	}
}

func TestCreateAutomation_MissingTime(t *testing.T) {
	eng, reg := newTestEngine(t)
	app := automationApp(eng, reg)

	body := map[string]any{
		"name":    "No Time",
		"enabled": true,
		"when": map[string]any{
			"type": "time",
		},
		"then": []any{
			map[string]any{
				"device_ids": []string{"dev-1"},
				"state":      map[string]any{"on": true},
			},
		},
	}
	resp := doRequest(t, app, http.MethodPost, "/automations", body)
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status: got %d want 400 for missing time", resp.StatusCode)
	}
}

func TestCreateAutomation_InvalidChangeType(t *testing.T) {
	eng, reg := newTestEngine(t)
	app := automationApp(eng, reg)

	body := map[string]any{
		"name":    "Bad Change",
		"enabled": true,
		"when": map[string]any{
			"type":      "device_state",
			"device_id": "sensor-1",
			"key":       "motion",
			"change":    "explodes",
		},
		"then": []any{
			map[string]any{
				"device_ids": []string{"dev-1"},
				"state":      map[string]any{"on": true},
			},
		},
	}
	resp := doRequest(t, app, http.MethodPost, "/automations", body)
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status: got %d want 400 for invalid change type", resp.StatusCode)
	}
}

func TestCreateAutomation_MissingValue(t *testing.T) {
	eng, reg := newTestEngine(t)
	app := automationApp(eng, reg)

	body := map[string]any{
		"name":    "No Value",
		"enabled": true,
		"when": map[string]any{
			"type":      "device_state",
			"device_id": "sensor-1",
			"key":       "motion",
			"change":    "becomes",
			// value is missing
		},
		"then": []any{
			map[string]any{
				"device_ids": []string{"dev-1"},
				"state":      map[string]any{"on": true},
			},
		},
	}
	resp := doRequest(t, app, http.MethodPost, "/automations", body)
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status: got %d want 400 for missing value on becomes change", resp.StatusCode)
	}
}

func TestCreateAutomation_NoActions(t *testing.T) {
	eng, reg := newTestEngine(t)
	app := automationApp(eng, reg)

	body := map[string]any{
		"name":    "No Actions",
		"enabled": true,
		"when": map[string]any{
			"type": "time",
			"time": "08:00",
		},
		"then": []any{},
	}
	resp := doRequest(t, app, http.MethodPost, "/automations", body)
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status: got %d want 400 for empty then", resp.StatusCode)
	}
}

func TestCreateAutomation_ActionNoTargets(t *testing.T) {
	eng, reg := newTestEngine(t)
	app := automationApp(eng, reg)

	body := map[string]any{
		"name":    "No Targets",
		"enabled": true,
		"when": map[string]any{
			"type": "time",
			"time": "08:00",
		},
		"then": []any{
			map[string]any{
				"state": map[string]any{"on": true},
				// no device_ids or device_type
			},
		},
	}
	resp := doRequest(t, app, http.MethodPost, "/automations", body)
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status: got %d want 400 for action with no targets", resp.StatusCode)
	}
}

func TestCreateAutomation_ActionNoState(t *testing.T) {
	eng, reg := newTestEngine(t)
	app := automationApp(eng, reg)

	body := map[string]any{
		"name":    "No State",
		"enabled": true,
		"when": map[string]any{
			"type": "time",
			"time": "08:00",
		},
		"then": []any{
			map[string]any{
				"device_ids": []string{"dev-1"},
			},
		},
	}
	resp := doRequest(t, app, http.MethodPost, "/automations", body)
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status: got %d want 400 for action with no state", resp.StatusCode)
	}
}

func TestCreateAutomation_InvalidDay(t *testing.T) {
	eng, reg := newTestEngine(t)
	app := automationApp(eng, reg)

	body := map[string]any{
		"name":    "Bad Day",
		"enabled": true,
		"when": map[string]any{
			"type": "time",
			"time": "08:00",
			"days": []string{"mon", "funday"},
		},
		"then": []any{
			map[string]any{
				"device_ids": []string{"dev-1"},
				"state":      map[string]any{"on": true},
			},
		},
	}
	resp := doRequest(t, app, http.MethodPost, "/automations", body)
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status: got %d want 400 for invalid day", resp.StatusCode)
	}
}

func TestCreateAutomation_MissingDeviceID(t *testing.T) {
	eng, reg := newTestEngine(t)
	app := automationApp(eng, reg)

	body := map[string]any{
		"name":    "No Device",
		"enabled": true,
		"when": map[string]any{
			"type":   "device_state",
			"key":    "motion",
			"change": "becomes",
			"value":  true,
		},
		"then": []any{
			map[string]any{
				"device_ids": []string{"dev-1"},
				"state":      map[string]any{"on": true},
			},
		},
	}
	resp := doRequest(t, app, http.MethodPost, "/automations", body)
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status: got %d want 400 for missing device_id", resp.StatusCode)
	}
}

func TestCreateAutomation_MissingKey(t *testing.T) {
	eng, reg := newTestEngine(t)
	app := automationApp(eng, reg)

	body := map[string]any{
		"name":    "No Key",
		"enabled": true,
		"when": map[string]any{
			"type":      "device_state",
			"device_id": "sensor-1",
			"change":    "becomes",
			"value":     true,
		},
		"then": []any{
			map[string]any{
				"device_ids": []string{"dev-1"},
				"state":      map[string]any{"on": true},
			},
		},
	}
	resp := doRequest(t, app, http.MethodPost, "/automations", body)
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status: got %d want 400 for missing key", resp.StatusCode)
	}
}

// ─── URL-param ID overrides body ID ──────────────────────────────────────────

func TestUpdateAutomation_IDOverride(t *testing.T) {
	eng, reg := newTestEngine(t)
	app := automationApp(eng, reg)

	// Create a rule and capture its real ID.
	createBody := createRuleViaAPI(t, app, "Override Test")
	realID := extractID(t, createBody)

	// Build an update body that attempts to inject a different ID.
	updateBody := sampleRuleBody("Updated Override")
	updateBody["id"] = "attacker-injected-id"

	resp := doRequest(t, app, http.MethodPut, "/automations/"+realID, updateBody)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("update: got %d want 200", resp.StatusCode)
	}
	body := decodeBody(t, resp)
	data := body["data"].(map[string]any)

	// The response ID must equal the URL-param ID, not the injected body ID.
	if data["id"] != realID {
		t.Errorf("id: got %v want %q (URL param ID must win over body ID)", data["id"], realID)
	}
	if data["id"] == "attacker-injected-id" {
		t.Error("body ID must not override the URL param ID")
	}
}

// ─── Time-based rule ─────────────────────────────────────────────────────────

func TestCreateAutomation_TimeRule(t *testing.T) {
	eng, reg := newTestEngine(t)
	app := automationApp(eng, reg)

	body := sampleTimeRuleBody("Morning Lights")
	resp := doRequest(t, app, http.MethodPost, "/automations", body)
	if resp.StatusCode != http.StatusCreated {
		t.Errorf("status: got %d want 201", resp.StatusCode)
	}
	decoded := decodeBody(t, resp)
	data := decoded["data"].(map[string]any)
	when := data["when"].(map[string]any)
	if when["type"] != "time" {
		t.Errorf("when.type: got %v want time", when["type"])
	}
	if when["time"] != "08:00" {
		t.Errorf("when.time: got %v want 08:00", when["time"])
	}
}

func TestCreateAutomation_TimeRuleWithDays(t *testing.T) {
	eng, reg := newTestEngine(t)
	app := automationApp(eng, reg)

	body := map[string]any{
		"name":    "Weekend Rule",
		"enabled": true,
		"when": map[string]any{
			"type": "time",
			"time": "09:00",
			"days": []string{"sat", "sun"},
		},
		"then": []any{
			map[string]any{
				"device_type": "blind",
				"state":       map[string]any{"position": 0},
			},
		},
	}
	resp := doRequest(t, app, http.MethodPost, "/automations", body)
	if resp.StatusCode != http.StatusCreated {
		t.Errorf("status: got %d want 201", resp.StatusCode)
	}
	decoded := decodeBody(t, resp)
	data := decoded["data"].(map[string]any)
	when := data["when"].(map[string]any)
	days := when["days"].([]any)
	if len(days) != 2 {
		t.Errorf("days: got %d, want 2", len(days))
	}
}

// ─── Trigger endpoint ─────────────────────────────────────────────────────────

func TestTriggerAutomation_OK(t *testing.T) {
	eng, reg := newTestEngine(t)
	app := automationApp(eng, reg)

	createBody := createRuleViaAPI(t, app, "Triggerable")
	id := extractID(t, createBody)

	resp := doRequest(t, app, http.MethodPost, "/automations/"+id+"/trigger", nil)
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status: got %d want 200", resp.StatusCode)
	}
	body := decodeBody(t, resp)
	data := body["data"].(map[string]any)
	if data["executed"] != true {
		t.Errorf("executed: got %v want true", data["executed"])
	}
}

func TestTriggerAutomation_DryRun(t *testing.T) {
	eng, reg := newTestEngine(t)
	app := automationApp(eng, reg)

	createBody := createRuleViaAPI(t, app, "Dry Run Test")
	id := extractID(t, createBody)

	resp := doRequest(t, app, http.MethodPost, "/automations/"+id+"/trigger?dry_run=true", nil)
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status: got %d want 200", resp.StatusCode)
	}
	body := decodeBody(t, resp)
	data := body["data"].(map[string]any)
	if data["executed"] != false {
		t.Errorf("executed: got %v want false for dry run", data["executed"])
	}
	if data["dry_run"] != true {
		t.Errorf("dry_run: got %v want true", data["dry_run"])
	}
}

func TestTriggerAutomation_NotFound(t *testing.T) {
	eng, reg := newTestEngine(t)
	app := automationApp(eng, reg)

	resp := doRequest(t, app, http.MethodPost, "/automations/ghost/trigger", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("status: got %d want 404", resp.StatusCode)
	}
}

// ─── Device type action ───────────────────────────────────────────────────────

func TestCreateAutomation_DeviceTypeAction(t *testing.T) {
	eng, reg := newTestEngine(t)
	app := automationApp(eng, reg)

	body := map[string]any{
		"name":    "All Lights",
		"enabled": true,
		"when": map[string]any{
			"type": "time",
			"time": "22:00",
		},
		"then": []any{
			map[string]any{
				"device_type": "light",
				"state":       map[string]any{"on": true, "brightness": 20},
			},
		},
	}
	resp := doRequest(t, app, http.MethodPost, "/automations", body)
	if resp.StatusCode != http.StatusCreated {
		t.Errorf("status: got %d want 201", resp.StatusCode)
	}
}

// ─── "any" change type ───────────────────────────────────────────────────────

func TestCreateAutomation_AnyChangeType(t *testing.T) {
	eng, reg := newTestEngine(t)
	app := automationApp(eng, reg)

	// Seed the device referenced in the when clause.
	sensor := &registry.Device{
		ID:       "sensor-1",
		Name:     "Motion Sensor",
		Type:     registry.TypeSensor,
		PluginID: "test",
		State:    map[string]any{"motion": false},
	}
	if err := reg.Save(sensor); err != nil {
		t.Fatalf("seed sensor: %v", err)
	}

	body := map[string]any{
		"name":    "Any Motion",
		"enabled": true,
		"when": map[string]any{
			"type":      "device_state",
			"device_id": "sensor-1",
			"key":       "motion",
			"change":    "any",
		},
		"then": []any{
			map[string]any{
				"device_type": "light",
				"state":       map[string]any{"on": true},
			},
		},
	}
	resp := doRequest(t, app, http.MethodPost, "/automations", body)
	if resp.StatusCode != http.StatusCreated {
		t.Errorf("status: got %d want 201 for 'any' change type (no value needed)", resp.StatusCode)
	}
}
