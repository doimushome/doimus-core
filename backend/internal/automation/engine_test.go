package automation

import (
	"encoding/json"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/doimus/backend/internal/coerce"
	"github.com/doimus/backend/internal/registry"
	_ "github.com/mattn/go-sqlite3"
)

// ─── Test doubles ─────────────────────────────────────────────────────────────

// fakeBroadcaster records events for assertion.
type fakeBroadcaster struct {
	mu     sync.Mutex
	events []string
}

func (fb *fakeBroadcaster) Broadcast(event string, _ any) {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	fb.events = append(fb.events, event)
}

func (fb *fakeBroadcaster) received(event string) bool {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	for _, e := range fb.events {
		if e == event {
			return true
		}
	}
	return false
}

// fakeForwarder records the device writes the engine forwards to the plugin.
// executeRule runs synchronously in-process, so it is used from one goroutine
// and needs no lock.
type fakeForwarder struct {
	calls     map[string]map[string]any
	broadcast map[string]map[string]any
}

func (ff *fakeForwarder) SetValueToDevice(deviceID, key string, value any) {
	if ff.calls == nil {
		ff.calls = make(map[string]map[string]any)
	}
	if ff.calls[deviceID] == nil {
		ff.calls[deviceID] = make(map[string]any)
	}
	ff.calls[deviceID][key] = value
}

func (ff *fakeForwarder) BroadcastHubDeviceState(deviceID string, state map[string]any) {
	if ff.broadcast == nil {
		ff.broadcast = make(map[string]map[string]any)
	}
	copied := make(map[string]any, len(state))
	for key, value := range state {
		copied[key] = value
	}
	ff.broadcast[deviceID] = copied
}

// newTestRegistry creates a Registry backed by an in-memory SQLite store.
func newTestRegistry(t *testing.T) *registry.Registry {
	t.Helper()
	store, err := registry.NewStore(":memory:", "")
	if err != nil {
		t.Fatalf("registry.NewStore: %v", err)
	}
	reg, err := registry.NewRegistry(store)
	if err != nil {
		t.Fatalf("registry.NewRegistry: %v", err)
	}
	return reg
}

// newTestEngine creates an Engine with an in-memory store and broadcaster.
func newTestEngine(t *testing.T) (*Engine, *registry.Store, *fakeBroadcaster, *registry.Registry) {
	t.Helper()
	store, err := registry.NewStore(":memory:", "test-secret")
	if err != nil {
		t.Fatalf("registry.NewStore: %v", err)
	}
	hub := &fakeBroadcaster{}
	reg := newTestRegistry(t)
	log := slog.New(slog.DiscardHandler)

	eng, err := NewEngine(store, reg, hub, log, nil)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	return eng, store, hub, reg
}

// sampleRule builds a minimal AutomationRule for tests.
func sampleRule(name string) *AutomationRule {
	return &AutomationRule{
		Name:    name,
		Enabled: true,
		When: When{
			Type:     "device_state",
			DeviceID: "sensor-1",
			Key:      "motion",
			Change:   "becomes",
			Value:    true,
		},
		Then: []ThenAction{
			{
				DeviceIDs: []string{"light-1"},
				State:     map[string]any{"on": true},
			},
		},
	}
}

// ─── Engine CRUD ──────────────────────────────────────────────────────────────

func TestEngine_Create(t *testing.T) {
	eng, _, _, _ := newTestEngine(t)

	rule := sampleRule("Night Light")
	if err := eng.Create(rule); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if rule.ID == "" {
		t.Error("expected ID to be set after Create")
	}
	if rule.CreatedAt.IsZero() {
		t.Error("expected CreatedAt to be set after Create")
	}

	got, err := eng.GetByID(rule.ID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if got.Name != "Night Light" {
		t.Errorf("Name: got %q want %q", got.Name, "Night Light")
	}
}

func TestEngine_GetAll(t *testing.T) {
	eng, _, _, _ := newTestEngine(t)

	for _, name := range []string{"Rule A", "Rule B", "Rule C"} {
		if err := eng.Create(sampleRule(name)); err != nil {
			t.Fatalf("Create %q: %v", name, err)
		}
	}

	all := eng.GetAll()
	if len(all) != 3 {
		t.Errorf("GetAll: expected 3 rules, got %d", len(all))
	}
}

func TestEngine_GetByID_NotFound(t *testing.T) {
	eng, _, _, _ := newTestEngine(t)
	_, err := eng.GetByID("nonexistent")
	if err == nil {
		t.Fatal("expected error for unknown ID, got nil")
	}
}

func TestEngine_Update(t *testing.T) {
	eng, _, _, _ := newTestEngine(t)
	rule := sampleRule("Original")
	if err := eng.Create(rule); err != nil {
		t.Fatalf("Create: %v", err)
	}

	rule.Name = "Updated"
	rule.Enabled = false
	if err := eng.Update(rule); err != nil {
		t.Fatalf("Update: %v", err)
	}

	got, err := eng.GetByID(rule.ID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if got.Name != "Updated" {
		t.Errorf("Name: got %q want %q", got.Name, "Updated")
	}
	if got.Enabled {
		t.Error("expected Enabled=false after update")
	}
}

func TestEngine_Delete(t *testing.T) {
	eng, _, _, _ := newTestEngine(t)
	rule := sampleRule("To Delete")
	if err := eng.Create(rule); err != nil {
		t.Fatalf("Create: %v", err)
	}

	if err := eng.Delete(rule.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	_, err := eng.GetByID(rule.ID)
	if err == nil {
		t.Fatal("expected error after delete, got nil")
	}
}

func TestEngine_Toggle(t *testing.T) {
	eng, _, _, _ := newTestEngine(t)
	rule := sampleRule("Toggleable")
	rule.Enabled = true
	if err := eng.Create(rule); err != nil {
		t.Fatalf("Create: %v", err)
	}

	toggled, err := eng.Toggle(rule.ID)
	if err != nil {
		t.Fatalf("Toggle: %v", err)
	}
	if toggled.Enabled {
		t.Error("expected Enabled=false after toggle from true")
	}

	toggled2, err := eng.Toggle(rule.ID)
	if err != nil {
		t.Fatalf("Toggle back: %v", err)
	}
	if !toggled2.Enabled {
		t.Error("expected Enabled=true after second toggle")
	}
}

func TestEngine_Toggle_NotFound(t *testing.T) {
	eng, _, _, _ := newTestEngine(t)
	_, err := eng.Toggle("ghost-id")
	if err == nil {
		t.Fatal("expected error toggling nonexistent rule, got nil")
	}
}

// ─── EvaluateDeviceChange ─────────────────────────────────────────────────────

func TestEngine_EvaluateDeviceChange_Becomes(t *testing.T) {
	eng, _, hub, reg := newTestEngine(t)

	// Seed a target device.
	light := &registry.Device{
		ID:       "light-1",
		Name:     "Test Light",
		Type:     registry.TypeLight,
		PluginID: "test",
		State:    map[string]any{"on": false},
	}
	if err := reg.Save(light); err != nil {
		t.Fatalf("seed light: %v", err)
	}

	rule := &AutomationRule{
		Name:    "Motion Rule",
		Enabled: true,
		When: When{
			Type:     "device_state",
			DeviceID: "sensor-1",
			Key:      "motion",
			Change:   "becomes",
			Value:    true,
		},
		Then: []ThenAction{
			{DeviceIDs: []string{"light-1"}, State: map[string]any{"on": true}},
		},
	}
	if err := eng.Create(rule); err != nil {
		t.Fatalf("Create: %v", err)
	}

	eng.EvaluateDeviceChange("sensor-1", map[string]any{"motion": true})
	time.Sleep(50 * time.Millisecond)

	if !hub.received("automation_triggered") {
		t.Error("expected automation_triggered broadcast")
	}
	if !hub.received("device_updated") {
		t.Error("expected device_updated broadcast")
	}
}

func TestEngine_EvaluateDeviceChange_WrongValue(t *testing.T) {
	eng, _, hub, _ := newTestEngine(t)

	rule := sampleRule("Motion Rule")
	if err := eng.Create(rule); err != nil {
		t.Fatalf("Create: %v", err)
	}

	// Trigger with motion=false — should NOT fire (becomes true).
	eng.EvaluateDeviceChange("sensor-1", map[string]any{"motion": false})
	time.Sleep(50 * time.Millisecond)

	if hub.received("automation_triggered") {
		t.Error("did not expect automation_triggered when value does not match")
	}
}

func TestEngine_EvaluateDeviceChange_WrongDevice(t *testing.T) {
	eng, _, hub, _ := newTestEngine(t)

	rule := sampleRule("Motion Rule")
	if err := eng.Create(rule); err != nil {
		t.Fatalf("Create: %v", err)
	}

	// Different device ID — should NOT fire.
	eng.EvaluateDeviceChange("sensor-999", map[string]any{"motion": true})
	time.Sleep(50 * time.Millisecond)

	if hub.received("automation_triggered") {
		t.Error("did not expect trigger for a different device ID")
	}
}

func TestEngine_EvaluateDeviceChange_DisabledRule(t *testing.T) {
	eng, _, hub, _ := newTestEngine(t)

	rule := sampleRule("Disabled")
	rule.Enabled = false
	if err := eng.Create(rule); err != nil {
		t.Fatalf("Create: %v", err)
	}

	eng.EvaluateDeviceChange("sensor-1", map[string]any{"motion": true})
	time.Sleep(50 * time.Millisecond)

	if hub.received("automation_triggered") {
		t.Error("did not expect disabled rule to trigger")
	}
}

func TestEngine_EvaluateDeviceChange_MissingKey(t *testing.T) {
	eng, _, hub, _ := newTestEngine(t)

	rule := sampleRule("Motion Rule")
	if err := eng.Create(rule); err != nil {
		t.Fatalf("Create: %v", err)
	}

	// State does not contain the trigger key at all.
	eng.EvaluateDeviceChange("sensor-1", map[string]any{"temperature": 22.0})
	time.Sleep(50 * time.Millisecond)

	if hub.received("automation_triggered") {
		t.Error("did not expect trigger when state key is missing")
	}
}

func TestEngine_EvaluateDeviceChange_Above(t *testing.T) {
	eng, _, hub, _ := newTestEngine(t)

	rule := &AutomationRule{
		Name:    "High Temp",
		Enabled: true,
		When: When{
			Type:     "device_state",
			DeviceID: "sensor-temp",
			Key:      "temperature",
			Change:   "above",
			Value:    25.0,
		},
		Then: []ThenAction{},
	}
	if err := eng.Create(rule); err != nil {
		t.Fatalf("Create: %v", err)
	}

	// Temperature above threshold → should trigger.
	eng.EvaluateDeviceChange("sensor-temp", map[string]any{"temperature": 30.0})
	time.Sleep(50 * time.Millisecond)

	if !hub.received("automation_triggered") {
		t.Error("expected automation_triggered for temperature above threshold")
	}
}

func TestEngine_EvaluateDeviceChange_Below(t *testing.T) {
	eng, _, hub, _ := newTestEngine(t)

	rule := &AutomationRule{
		Name:    "Low Temp",
		Enabled: true,
		When: When{
			Type:     "device_state",
			DeviceID: "sensor-temp",
			Key:      "temperature",
			Change:   "below",
			Value:    18.0,
		},
		Then: []ThenAction{},
	}
	if err := eng.Create(rule); err != nil {
		t.Fatalf("Create: %v", err)
	}

	// Temperature below threshold → should trigger.
	eng.EvaluateDeviceChange("sensor-temp", map[string]any{"temperature": 15.0})
	time.Sleep(50 * time.Millisecond)

	if !hub.received("automation_triggered") {
		t.Error("expected automation_triggered for temperature below threshold")
	}

	// Temperature above threshold → should NOT trigger.
	hub.events = nil
	eng.EvaluateDeviceChange("sensor-temp", map[string]any{"temperature": 20.0})
	time.Sleep(50 * time.Millisecond)

	if hub.received("automation_triggered") {
		t.Error("did not expect trigger when temperature is above threshold for 'below' rule")
	}
}

func TestEngine_EvaluateDeviceChange_Any(t *testing.T) {
	eng, _, hub, _ := newTestEngine(t)

	rule := &AutomationRule{
		Name:    "Any Change",
		Enabled: true,
		When: When{
			Type:     "device_state",
			DeviceID: "sensor-1",
			Key:      "motion",
			Change:   "any",
		},
		Then: []ThenAction{},
	}
	if err := eng.Create(rule); err != nil {
		t.Fatalf("Create: %v", err)
	}

	// Any value for motion should trigger.
	eng.EvaluateDeviceChange("sensor-1", map[string]any{"motion": true})
	time.Sleep(50 * time.Millisecond)

	if !hub.received("automation_triggered") {
		t.Error("expected automation_triggered for 'any' change type")
	}

	hub.events = nil
	eng.EvaluateDeviceChange("sensor-1", map[string]any{"motion": false})
	time.Sleep(50 * time.Millisecond)

	if !hub.received("automation_triggered") {
		t.Error("expected automation_triggered for 'any' change type with false value")
	}
}

// ─── ThenAction with device_type resolution ──────────────────────────────────

func TestEngine_ThenAction_DeviceType(t *testing.T) {
	eng, _, hub, reg := newTestEngine(t)

	// Seed multiple blinds.
	for _, id := range []string{"blind-1", "blind-2", "light-1"} {
		d := &registry.Device{
			ID:       id,
			Name:     id,
			PluginID: "test",
			State:    map[string]any{},
		}
		if id == "light-1" {
			d.Type = registry.TypeLight
		} else {
			d.Type = registry.TypeBlind
		}
		if err := reg.Save(d); err != nil {
			t.Fatalf("seed device %s: %v", id, err)
		}
	}

	rule := &AutomationRule{
		Name:    "Close All Blinds",
		Enabled: true,
		When: When{
			Type:     "device_state",
			DeviceID: "sensor-1",
			Key:      "button",
			Change:   "becomes",
			Value:    true,
		},
		Then: []ThenAction{
			{
				DeviceType: "blind",
				State:      map[string]any{"position": 0},
			},
		},
	}
	if err := eng.Create(rule); err != nil {
		t.Fatalf("Create: %v", err)
	}

	eng.EvaluateDeviceChange("sensor-1", map[string]any{"button": true})
	time.Sleep(100 * time.Millisecond)

	if !hub.received("automation_triggered") {
		t.Error("expected automation_triggered")
	}

	// Verify both blinds got updated but not the light.
	b1, _ := reg.GetByID("blind-1")
	b2, _ := reg.GetByID("blind-2")
	l1, _ := reg.GetByID("light-1")

	// The rule's own state values are JSON numbers, so compare them as
	// numbers rather than as a specific Go type.
	if pos, ok := coerce.Float(b1.State["position"]); !ok || pos != 0 {
		t.Errorf("blind-1 position: got %v, want 0", b1.State["position"])
	}
	if pos, ok := coerce.Float(b2.State["position"]); !ok || pos != 0 {
		t.Errorf("blind-2 position: got %v, want 0", b2.State["position"])
	}
	if _, hasPos := l1.State["position"]; hasPos {
		t.Error("light-1 should not have position set")
	}
}

func TestEngine_ThenAction_DeviceTypeSkipsVirtual(t *testing.T) {
	// A virtual blind is an intelligence service's status device, not a
	// shutter: a type-wide action must not command it.
	eng, _, _, reg := newTestEngine(t)
	for _, d := range []*registry.Device{
		{ID: "blind-real", Name: "blind-real", Type: registry.TypeBlind, PluginID: "shelly", State: map[string]any{}},
		{ID: "blind-virtual", Name: "blind-virtual", Type: registry.TypeBlind, PluginID: "intel",
			State:    map[string]any{},
			Metadata: map[string]any{"virtual": true}},
	} {
		if err := reg.Save(d); err != nil {
			t.Fatalf("seed %s: %v", d.ID, err)
		}
	}

	got := eng.resolveActionTargets(ThenAction{DeviceType: "blind", State: map[string]any{"position": 0}})
	if len(got) != 1 || got[0] != "blind-real" {
		t.Fatalf("type-wide action targets = %v; want only blind-real", got)
	}
	// An explicit id is still honoured: the exclusion is only for type-wide fan-out.
	got = eng.resolveActionTargets(ThenAction{DeviceIDs: []string{"blind-virtual"}, State: map[string]any{"position": 0}})
	if len(got) != 1 || got[0] != "blind-virtual" {
		t.Fatalf("explicit id targets = %v; want blind-virtual", got)
	}
}

func TestEngine_ThenAction_SpecificDeviceIDs(t *testing.T) {
	eng, _, hub, reg := newTestEngine(t)

	// Seed devices.
	for _, id := range []string{"light-1", "light-2"} {
		d := &registry.Device{
			ID:       id,
			Name:     id,
			Type:     registry.TypeLight,
			PluginID: "test",
			State:    map[string]any{"on": false},
		}
		if err := reg.Save(d); err != nil {
			t.Fatalf("seed device %s: %v", id, err)
		}
	}

	rule := &AutomationRule{
		Name:    "Specific Lights",
		Enabled: true,
		When: When{
			Type:     "device_state",
			DeviceID: "sensor-1",
			Key:      "motion",
			Change:   "becomes",
			Value:    true,
		},
		Then: []ThenAction{
			{
				DeviceIDs: []string{"light-1"},
				State:     map[string]any{"on": true},
			},
		},
	}
	if err := eng.Create(rule); err != nil {
		t.Fatalf("Create: %v", err)
	}

	eng.EvaluateDeviceChange("sensor-1", map[string]any{"motion": true})
	time.Sleep(100 * time.Millisecond)

	if !hub.received("automation_triggered") {
		t.Error("expected automation_triggered")
	}

	l1, _ := reg.GetByID("light-1")
	l2, _ := reg.GetByID("light-2")

	if l1.State["on"] != true {
		t.Errorf("light-1 on: got %v, want true", l1.State["on"])
	}
	if l2.State["on"] != false {
		t.Errorf("light-2 on: got %v, want false (should not have been changed)", l2.State["on"])
	}
}

// TestEngine_ThenAction_ForwardsToPlugin pins the fix for automations that
// updated the hub's cached state but never commanded the physical device.
func TestEngine_ThenAction_ForwardsToPlugin(t *testing.T) {
	eng, _, _, reg := newTestEngine(t)

	fwd := &fakeForwarder{}
	eng.SetCommandForwarder(fwd)

	if err := reg.Save(&registry.Device{
		ID:       "blind-1",
		Name:     "Tapparella",
		Type:     registry.TypeBlind,
		PluginID: "tuya",
		State:    map[string]any{"position": 100},
	}); err != nil {
		t.Fatalf("seed blind: %v", err)
	}

	rule := &AutomationRule{
		ID:      "close-blind",
		Name:    "Close Blind",
		Enabled: true,
		Then: []ThenAction{
			{DeviceIDs: []string{"blind-1"}, State: map[string]any{"position": 0}},
		},
	}

	// executeRule runs synchronously in-process (only its callers wrap it in a
	// goroutine), so no sleep is needed.
	eng.executeRule(rule, nil)

	if got := fwd.calls["blind-1"]["position"]; got != 0 {
		t.Errorf("plugin forward: got %v, want 0", got)
	}

	b, err := reg.GetByID("blind-1")
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if b.State["position"] != 0 {
		t.Errorf("cached state position: got %v, want 0", b.State["position"])
	}
}

// ─── PruneByDeviceID ─────────────────────────────────────────────────────────

func TestEngine_PruneByDeviceID(t *testing.T) {
	eng, _, _, _ := newTestEngine(t)

	rule1 := &AutomationRule{
		Name:    "Rule 1",
		Enabled: true,
		When: When{
			Type:     "device_state",
			DeviceID: "sensor-1",
			Key:      "motion",
			Change:   "becomes",
			Value:    true,
		},
		Then: []ThenAction{
			{DeviceIDs: []string{"light-1"}, State: map[string]any{"on": true}},
		},
	}
	rule2 := &AutomationRule{
		Name:    "Rule 2",
		Enabled: true,
		When: When{
			Type:     "device_state",
			DeviceID: "sensor-2",
			Key:      "motion",
			Change:   "becomes",
			Value:    true,
		},
		Then: []ThenAction{
			{DeviceIDs: []string{"light-1"}, State: map[string]any{"on": true}},
		},
	}

	if err := eng.Create(rule1); err != nil {
		t.Fatalf("Create rule1: %v", err)
	}
	if err := eng.Create(rule2); err != nil {
		t.Fatalf("Create rule2: %v", err)
	}

	// Prune rules referencing sensor-1.
	eng.PruneByDeviceID("sensor-1")

	all := eng.GetAll()
	if len(all) != 1 {
		t.Fatalf("expected 1 rule after prune, got %d", len(all))
	}
	if all[0].Name != "Rule 2" {
		t.Errorf("expected Rule 2 to survive, got %q", all[0].Name)
	}
}

// ─── scheduleRule: time + days conversion ─────────────────────────────────────

func TestWhenToCron(t *testing.T) {
	tests := []struct {
		name string
		when When
		want string
	}{
		{
			name: "simple time",
			when: When{Type: "time", Time: "08:30"},
			want: "30 8 * * *",
		},
		{
			name: "weekdays",
			when: When{Type: "time", Time: "09:00", Days: []string{"mon", "tue", "wed", "thu", "fri"}},
			want: "0 9 * * 1,2,3,4,5",
		},
		{
			name: "weekends",
			when: When{Type: "time", Time: "22:00", Days: []string{"sat", "sun"}},
			want: "0 22 * * 6,0",
		},
		{
			name: "single day",
			when: When{Type: "time", Time: "12:00", Days: []string{"mon"}},
			want: "0 12 * * 1",
		},
		{
			name: "all 7 days is same as no days",
			when: When{Type: "time", Time: "06:00", Days: []string{"mon", "tue", "wed", "thu", "fri", "sat", "sun"}},
			want: "0 6 * * *",
		},
		{
			name: "empty days",
			when: When{Type: "time", Time: "18:00"},
			want: "0 18 * * *",
		},
		{
			name: "timezone",
			when: When{Type: "time", Time: "17:25", Timezone: "Europe/Rome"},
			want: "CRON_TZ=Europe/Rome 25 17 * * *",
		},
		{
			name: "timezone with days",
			when: When{Type: "time", Time: "22:00", Days: []string{"sat", "sun"}, Timezone: "America/New_York"},
			want: "CRON_TZ=America/New_York 0 22 * * 6,0",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := whenToCron(tc.when)
			if got != tc.want {
				t.Errorf("whenToCron(%+v) = %q, want %q", tc.when, got, tc.want)
			}
		})
	}
}

func TestUnmarshalJSON_V3Direct(t *testing.T) {
	v3JSON := `{
		"id": "rule-v3",
		"name": "V3 Rule",
		"enabled": true,
		"when": {
			"type": "time",
			"time": "07:30",
			"days": ["mon", "tue", "wed", "thu", "fri"]
		},
		"then": [
			{"device_ids": ["light-1"], "state": {"on": true, "brightness": 80}}
		],
		"metadata": {"version": 3}
	}`

	var rule AutomationRule
	if err := json.Unmarshal([]byte(v3JSON), &rule); err != nil {
		t.Fatalf("UnmarshalJSON: %v", err)
	}

	if rule.When.Type != "time" {
		t.Errorf("When.Type: got %q, want %q", rule.When.Type, "time")
	}
	if rule.When.Time != "07:30" {
		t.Errorf("When.Time: got %q, want %q", rule.When.Time, "07:30")
	}
	if len(rule.When.Days) != 5 {
		t.Errorf("When.Days: got %d, want 5", len(rule.When.Days))
	}
	if len(rule.Then) != 1 {
		t.Fatalf("Then: got %d, want 1", len(rule.Then))
	}
	if rule.Then[0].DeviceIDs[0] != "light-1" {
		t.Errorf("Then[0].DeviceIDs[0]: got %q, want %q", rule.Then[0].DeviceIDs[0], "light-1")
	}
}

// ─── valuesEqual / normalizeNumber ───────────────────────────────────────────

func TestValuesEqual(t *testing.T) {
	tests := []struct {
		name string
		a    any
		b    any
		want bool
	}{
		{"bool equal", true, true, true},
		{"bool unequal", true, false, false},
		{"int64 equal", int64(42), int64(42), true},
		{"float64 whole number vs int64", float64(10), int64(10), true},
		{"float64 unequal", float64(1.5), float64(2.5), false},
		{"string equal", "on", "on", true},
		{"string unequal", "on", "off", false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := coerce.Equal(tc.a, tc.b)
			if got != tc.want {
				t.Errorf("coerce.Equal(%v, %v) = %v, want %v", tc.a, tc.b, got, tc.want)
			}
		})
	}
}

// ─── serialization helpers ────────────────────────────────────────────────────

func TestRuleToRow_RoundTrip(t *testing.T) {
	rule := &AutomationRule{
		ID:      "rule-rt",
		Name:    "Round Trip",
		Enabled: true,
		When: When{
			Type: "time",
			Time: "08:00",
			Days: []string{"mon", "tue", "wed"},
		},
		Then: []ThenAction{
			{DeviceIDs: []string{"dev-2"}, State: map[string]any{"on": true}},
		},
		CreatedAt: time.Now().UTC(),
	}

	row, err := ruleToRow(rule)
	if err != nil {
		t.Fatalf("ruleToRow: %v", err)
	}
	if row.ID != rule.ID {
		t.Errorf("row.ID: got %q want %q", row.ID, rule.ID)
	}
	if !json.Valid([]byte(row.Data)) {
		t.Error("row.Data is not valid JSON")
	}

	restored, err := rowToRule(row)
	if err != nil {
		t.Fatalf("rowToRule: %v", err)
	}
	if restored.Name != rule.Name {
		t.Errorf("restored Name: got %q want %q", restored.Name, rule.Name)
	}
	if len(restored.Then) != 1 {
		t.Errorf("restored Then length: got %d want 1", len(restored.Then))
	}
	if restored.When.Type != "time" {
		t.Errorf("restored When.Type: got %q want %q", restored.When.Type, "time")
	}
	if len(restored.When.Days) != 3 {
		t.Errorf("restored When.Days: got %d want 3", len(restored.When.Days))
	}
}

func TestRowToRule_InvalidJSON(t *testing.T) {
	row := registry.AutomationRow{
		ID:   "bad",
		Data: `{not valid json`,
	}
	_, err := rowToRule(row)
	if err == nil {
		t.Fatal("expected error for invalid JSON, got nil")
	}
}

func TestRowToRule_EnabledFromColumn(t *testing.T) {
	// The JSON blob says disabled, but the column says enabled. The column is
	// authoritative (Toggle only writes the column), so rowToRule must return
	// enabled=true — otherwise a toggle is lost on the next restart.
	rule := &AutomationRule{
		ID:      "toggle-persist",
		Name:    "Toggle Persist",
		Enabled: false,
		When:    When{Type: "device_state", DeviceID: "dev-1", Key: "on", Change: "becomes", Value: true},
		Then:    []ThenAction{},
	}
	row, err := ruleToRow(rule)
	if err != nil {
		t.Fatalf("ruleToRow: %v", err)
	}
	row.Enabled = true // simulate SetAutomationEnabled(id, true)

	restored, err := rowToRule(row)
	if err != nil {
		t.Fatalf("rowToRule: %v", err)
	}
	if !restored.Enabled {
		t.Error("expected Enabled=true from the column, got false (from the JSON blob)")
	}
}

func TestWhen_TimezoneJSONRoundTrip(t *testing.T) {
	original := When{Type: "time", Time: "17:25", Timezone: "Europe/Rome"}
	data, err := json.Marshal(original)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var decoded When
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if decoded.Timezone != "Europe/Rome" {
		t.Errorf("Timezone: got %q want %q", decoded.Timezone, "Europe/Rome")
	}

	// A rule without a timezone must not emit the field (backward compatible).
	plain := When{Type: "time", Time: "18:00"}
	plainData, err := json.Marshal(plain)
	if err != nil {
		t.Fatalf("Marshal plain: %v", err)
	}
	var plainDecoded map[string]any
	if err := json.Unmarshal(plainData, &plainDecoded); err != nil {
		t.Fatalf("Unmarshal plain: %v", err)
	}
	if _, present := plainDecoded["timezone"]; present {
		t.Error("timezone key should be omitted when empty")
	}
}

func TestNewEngine_SetsDefaultTimezone(t *testing.T) {
	rome, err := time.LoadLocation("Europe/Rome")
	if err != nil {
		t.Fatalf("LoadLocation: %v", err)
	}

	store, err := registry.NewStore(":memory:", "test-secret")
	if err != nil {
		t.Fatalf("registry.NewStore: %v", err)
	}
	reg := newTestRegistry(t)

	e, err := NewEngine(store, reg, &fakeBroadcaster{}, slog.New(slog.DiscardHandler), rome)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer e.Stop()
	if got := e.defaultTimezoneName(); got != "Europe/Rome" {
		t.Errorf("defaultTimezoneName: got %q want %q", got, "Europe/Rome")
	}

	// A nil location leaves the process-local zone in place.
	e2, err := NewEngine(store, reg, &fakeBroadcaster{}, slog.New(slog.DiscardHandler), nil)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer e2.Stop()
	if got := e2.defaultTimezoneName(); got != "" {
		t.Errorf("nil location should keep local zone, got %q", got)
	}
}

func TestEngine_CronSpecFor_AppliesHubDefault(t *testing.T) {
	rome, err := time.LoadLocation("Europe/Rome")
	if err != nil {
		t.Fatalf("LoadLocation: %v", err)
	}

	withDefault := &Engine{timezone: rome}

	// Zoneless rule inherits the hub default.
	got, ok := withDefault.cronSpecFor(&When{Type: "time", Time: "17:25"})
	if !ok {
		t.Fatal("expected a schedulable spec")
	}
	if got != "CRON_TZ=Europe/Rome 25 17 * * *" {
		t.Errorf("zoneless rule with hub default: got %q", got)
	}

	// A rule's own timezone wins over the hub default.
	got, _ = withDefault.cronSpecFor(&When{Type: "time", Time: "17:25", Timezone: "America/New_York"})
	if got != "CRON_TZ=America/New_York 25 17 * * *" {
		t.Errorf("rule timezone should win over hub default: got %q", got)
	}

	// No hub default -> no prefix (process-local zone, historical behaviour).
	noDefault := &Engine{timezone: time.Local}
	got, _ = noDefault.cronSpecFor(&When{Type: "time", Time: "17:25"})
	if got != "25 17 * * *" {
		t.Errorf("zoneless rule without hub default: got %q", got)
	}

	// A non-time rule yields no cron spec.
	if _, ok := noDefault.cronSpecFor(&When{Type: "device_state", DeviceID: "d", Key: "on", Change: "any"}); ok {
		t.Error("device_state rule should not yield a cron spec")
	}
}

// ─── Deep-copy correctness ────────────────────────────────────────────────────

func TestEngine_GetAll_ReturnsDeepCopies(t *testing.T) {
	eng, _, _, _ := newTestEngine(t)

	rule := &AutomationRule{
		Name:    "Original",
		Enabled: true,
		When: When{
			Type:     "device_state",
			DeviceID: "dev-1",
			Key:      "on",
			Change:   "becomes",
			Value:    true,
		},
		Then: []ThenAction{
			{DeviceIDs: []string{"dev-2"}, State: map[string]any{"on": true, "brightness": 75}},
		},
	}
	if err := eng.Create(rule); err != nil {
		t.Fatalf("Create: %v", err)
	}

	all := eng.GetAll()
	if len(all) != 1 {
		t.Fatalf("expected 1 rule, got %d", len(all))
	}

	// Mutate the returned copy.
	returned := all[0]
	returned.Name = "Mutated"
	returned.When.DeviceID = "hacked"
	returned.Then[0].State["on"] = false
	returned.Then[0].DeviceIDs[0] = "hacked"

	// Verify the engine's internal copy is unmodified.
	fresh := eng.GetAll()[0]
	if fresh.Name != "Original" {
		t.Errorf("Name mutated through copy: got %q want %q", fresh.Name, "Original")
	}
	if fresh.When.DeviceID != "dev-1" {
		t.Errorf("When.DeviceID mutated: got %q want %q", fresh.When.DeviceID, "dev-1")
	}
	if fresh.Then[0].State["on"] != true {
		t.Errorf("Then[0].State[on] mutated: got %v want true", fresh.Then[0].State["on"])
	}
	if fresh.Then[0].DeviceIDs[0] != "dev-2" {
		t.Errorf("Then[0].DeviceIDs[0] mutated: got %q want %q", fresh.Then[0].DeviceIDs[0], "dev-2")
	}
}

func TestEngine_GetByID_ReturnsDeepCopy(t *testing.T) {
	eng, _, _, _ := newTestEngine(t)

	rule := &AutomationRule{
		Name:    "GetByID Copy Test",
		Enabled: true,
		When: When{
			Type:     "device_state",
			DeviceID: "dev-1",
			Key:      "on",
			Change:   "becomes",
			Value:    true,
		},
		Then: []ThenAction{
			{DeviceIDs: []string{"dev-2"}, State: map[string]any{"on": true}},
		},
	}
	if err := eng.Create(rule); err != nil {
		t.Fatalf("Create: %v", err)
	}

	got, err := eng.GetByID(rule.ID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}

	// Mutate the returned copy.
	got.Name = "Mutated"
	got.Then[0].State["on"] = false

	// Verify the engine's internal copy is unmodified.
	fresh, err := eng.GetByID(rule.ID)
	if err != nil {
		t.Fatalf("GetByID (2nd): %v", err)
	}
	if fresh.Name != "GetByID Copy Test" {
		t.Errorf("Name mutated through copy: got %q want %q", fresh.Name, "GetByID Copy Test")
	}
	if fresh.Then[0].State["on"] != true {
		t.Errorf("Action State mutated: got %v want true", fresh.Then[0].State["on"])
	}
}

func TestEngine_Toggle_ReturnsDeepCopy(t *testing.T) {
	eng, _, _, _ := newTestEngine(t)

	rule := &AutomationRule{
		Name:    "Toggle Copy Test",
		Enabled: true,
		When: When{
			Type:     "device_state",
			DeviceID: "dev-1",
			Key:      "on",
			Change:   "becomes",
			Value:    true,
		},
		Then: []ThenAction{
			{DeviceIDs: []string{"dev-2"}, State: map[string]any{"on": true}},
		},
	}
	if err := eng.Create(rule); err != nil {
		t.Fatalf("Create: %v", err)
	}

	toggled, err := eng.Toggle(rule.ID)
	if err != nil {
		t.Fatalf("Toggle: %v", err)
	}

	// Mutate the returned copy.
	toggled.Name = "Mutated"
	toggled.Then[0].State["on"] = false

	// Verify the engine's internal copy is unmodified.
	fresh, err := eng.GetByID(rule.ID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if fresh.Name != "Toggle Copy Test" {
		t.Errorf("Name mutated through toggle copy: got %q want %q", fresh.Name, "Toggle Copy Test")
	}
	if fresh.Then[0].State["on"] != true {
		t.Errorf("Action State mutated through toggle copy: got %v want true", fresh.Then[0].State["on"])
	}
}

func TestDeepCopyRule_PreservesAllNestedStructures(t *testing.T) {
	original := &AutomationRule{
		ID:      "test-rule",
		Name:    "Deep Copy Full",
		Enabled: true,
		When: When{
			Type:     "device_state",
			DeviceID: "dev-1",
			Key:      "on",
			Change:   "becomes",
			Value:    true,
			Days:     []string{"mon", "wed"},
		},
		Then: []ThenAction{
			{DeviceIDs: []string{"dev-3"}, State: map[string]any{"on": true, "brightness": 75}},
			{DeviceType: "light", State: map[string]any{"on": false}},
		},
	}

	cp := deepCopyRule(original)

	// Verify the copy matches.
	if cp.ID != original.ID {
		t.Errorf("ID: got %q want %q", cp.ID, original.ID)
	}
	if len(cp.Then) != 2 {
		t.Errorf("Then: got %d want 2", len(cp.Then))
	}
	if cp.When.Type != "device_state" {
		t.Errorf("When.Type: got %q want %q", cp.When.Type, "device_state")
	}
	if len(cp.When.Days) != 2 {
		t.Errorf("When.Days: got %d want 2", len(cp.When.Days))
	}

	// Mutate every field of the copy and verify original is unaffected.
	cp.Name = "changed"
	cp.When.DeviceID = "changed"
	cp.When.Days[0] = "changed"
	cp.Then[0].State["on"] = false
	cp.Then[0].State["brightness"] = 0
	cp.Then[0].DeviceIDs[0] = "changed"
	cp.Then[1].DeviceType = "changed"

	// Assert original is unmodified.
	if original.Name != "Deep Copy Full" {
		t.Errorf("original Name mutated: got %q", original.Name)
	}
	if original.When.DeviceID != "dev-1" {
		t.Errorf("original When.DeviceID mutated: got %q", original.When.DeviceID)
	}
	if original.When.Days[0] != "mon" {
		t.Errorf("original When.Days[0] mutated: got %q", original.When.Days[0])
	}
	if original.Then[0].State["on"] != true {
		t.Errorf("original Then[0].State[on] mutated: got %v", original.Then[0].State["on"])
	}
	if original.Then[0].State["brightness"] != 75 {
		t.Errorf("original Then[0].State[brightness] mutated: got %v", original.Then[0].State["brightness"])
	}
	if original.Then[0].DeviceIDs[0] != "dev-3" {
		t.Errorf("original Then[0].DeviceIDs[0] mutated: got %q", original.Then[0].DeviceIDs[0])
	}
	if original.Then[1].DeviceType != "light" {
		t.Errorf("original Then[1].DeviceType mutated: got %q", original.Then[1].DeviceType)
	}
}

func TestDeepCopyRule_Nil(t *testing.T) {
	result := deepCopyRule(nil)
	if result != nil {
		t.Errorf("expected nil, got %v", result)
	}
}

// ─── Engine loads rules from store on startup ─────────────────────────────────

func TestEngine_LoadsRulesFromStore(t *testing.T) {
	store, err := registry.NewStore(":memory:", "test-secret")
	if err != nil {
		t.Fatalf("registry.NewStore: %v", err)
	}
	hub := &fakeBroadcaster{}
	log := slog.New(slog.DiscardHandler)

	// Pre-populate the store with a v3 rule.
	rule := &AutomationRule{
		ID:      "pre-loaded",
		Name:    "Pre-loaded Rule",
		Enabled: true,
		When: When{
			Type:     "device_state",
			DeviceID: "dev-x",
			Key:      "on",
			Change:   "becomes",
			Value:    true,
		},
		Then:      []ThenAction{},
		CreatedAt: time.Now().UTC(),
	}
	row, err := ruleToRow(rule)
	if err != nil {
		t.Fatalf("ruleToRow: %v", err)
	}
	if err := store.SaveAutomationRow(row); err != nil {
		t.Fatalf("SaveAutomationRow: %v", err)
	}

	reg := newTestRegistry(t)

	eng, err := NewEngine(store, reg, hub, log, nil)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	all := eng.GetAll()
	if len(all) != 1 {
		t.Errorf("expected 1 pre-loaded rule, got %d", len(all))
	}
	if all[0].ID != "pre-loaded" {
		t.Errorf("unexpected rule ID: %q", all[0].ID)
	}
}

// ─── Execution logging ───────────────────────────────────────────────────────

// ─── metadataMatches ─────────────────────────────────────────────────────────

func TestMetadataMatches_EmptyWant(t *testing.T) {
	if !metadataMatches(map[string]any{"a": "b"}, nil) {
		t.Error("metadataMatches with nil want should return true")
	}
	if !metadataMatches(map[string]any{}, map[string]any{}) {
		t.Error("metadataMatches with empty maps should return true")
	}
}

func TestMetadataMatches_AllMatch(t *testing.T) {
	meta := map[string]any{"zone": "plant", "floor": 1, "label": "indoor"}
	if !metadataMatches(meta, map[string]any{"zone": "plant"}) {
		t.Error("expected match for zone=plant")
	}
	if !metadataMatches(meta, map[string]any{"zone": "plant", "floor": 1}) {
		t.Error("expected match for zone=plant, floor=1")
	}
}

func TestMetadataMatches_Mismatch(t *testing.T) {
	meta := map[string]any{"zone": "plant", "floor": 1}
	if metadataMatches(meta, map[string]any{"zone": "kitchen"}) {
		t.Error("expected no match for wrong zone")
	}
	if metadataMatches(meta, map[string]any{"zone": "plant", "floor": 2}) {
		t.Error("expected no match for wrong floor")
	}
	if metadataMatches(meta, map[string]any{"zone": "plant", "nonexistent": "x"}) {
		t.Error("expected no match for missing key")
	}
}

func TestMetadataMatches_ScalarCoercionAndNestedValues(t *testing.T) {
	meta := map[string]any{
		"dimmable": "true",
		"floor":    "1",
		"ui":       map[string]any{"sections": []any{"a"}},
	}
	if !metadataMatches(meta, map[string]any{"dimmable": true}) {
		t.Error("string \"true\" should match boolean true")
	}
	if !metadataMatches(meta, map[string]any{"floor": 1}) {
		t.Error("string \"1\" should match number 1")
	}
	if metadataMatches(meta, map[string]any{"ui": map[string]any{"sections": []any{"b"}}}) {
		t.Error("different nested values should not match")
	}
	if metadataMatches(meta, map[string]any{"ui": map[string]any{"sections": []any{"a"}}}) == false {
		t.Error("identical nested values should match")
	}
}

func TestEngine_EvaluateDeviceChange_ConditionSkipped(t *testing.T) {
	eng, _, hub, _ := newTestEngine(t)

	rule := &AutomationRule{
		Name:    "Skipped Rule",
		Enabled: true,
		When: When{
			Type:     "device_state",
			DeviceID: "sensor-1",
			Key:      "motion",
			Change:   "becomes",
			Value:    true,
		},
		Then: []ThenAction{},
	}
	if err := eng.Create(rule); err != nil {
		t.Fatalf("Create: %v", err)
	}

	// Send wrong value — condition should be skipped.
	eng.EvaluateDeviceChange("sensor-1", map[string]any{"motion": false})
	time.Sleep(50 * time.Millisecond)

	if hub.received("automation_triggered") {
		t.Error("did not expect automation_triggered for wrong value")
	}
	if !hub.received("automation_log") {
		t.Error("expected automation_log broadcast for condition_skipped")
	}
}

// ─── Multi-condition (AND/OR) tests ──────────────────────────────────────────

func TestEngine_MultiCondition_AND_AllTrue(t *testing.T) {
	eng, _, hub, _ := newTestEngine(t)

	rule := &AutomationRule{
		Name:    "AND: motion AND temperature above 25",
		Enabled: true,
		When: When{
			Operator: "and",
			Conditions: []When{
				{Type: "device_state", DeviceID: "sensor-1", Key: "motion", Change: "becomes", Value: true},
				{Type: "device_state", DeviceID: "sensor-1", Key: "temperature", Change: "above", Value: 25.0},
			},
		},
		Then: []ThenAction{},
	}
	if err := eng.Create(rule); err != nil {
		t.Fatalf("Create: %v", err)
	}

	eng.EvaluateDeviceChange("sensor-1", map[string]any{"motion": true, "temperature": 26.0})
	time.Sleep(50 * time.Millisecond)

	if !hub.received("automation_triggered") {
		t.Error("expected automation_triggered when all AND conditions met")
	}
}

func TestEngine_MultiCondition_AND_PartialFalse(t *testing.T) {
	eng, _, hub, _ := newTestEngine(t)

	rule := &AutomationRule{
		Name:    "AND: motion AND temperature above 25",
		Enabled: true,
		When: When{
			Operator: "and",
			Conditions: []When{
				{Type: "device_state", DeviceID: "sensor-1", Key: "motion", Change: "becomes", Value: true},
				{Type: "device_state", DeviceID: "sensor-1", Key: "temperature", Change: "above", Value: 25.0},
			},
		},
		Then: []ThenAction{},
	}
	if err := eng.Create(rule); err != nil {
		t.Fatalf("Create: %v", err)
	}

	// motion true but temperature not above 25.
	eng.EvaluateDeviceChange("sensor-1", map[string]any{"motion": true, "temperature": 20.0})
	time.Sleep(50 * time.Millisecond)

	if hub.received("automation_triggered") {
		t.Error("did not expect automation_triggered when one AND condition false")
	}
}

func TestEngine_MultiCondition_OR_OneTrue(t *testing.T) {
	eng, _, hub, _ := newTestEngine(t)

	rule := &AutomationRule{
		Name:    "OR: door OR window",
		Enabled: true,
		When: When{
			Operator: "or",
			Conditions: []When{
				{Type: "device_state", DeviceID: "door-1", Key: "contact", Change: "becomes", Value: true},
				{Type: "device_state", DeviceID: "window-1", Key: "contact", Change: "becomes", Value: true},
			},
		},
		Then: []ThenAction{},
	}
	if err := eng.Create(rule); err != nil {
		t.Fatalf("Create: %v", err)
	}

	// Only door opens.
	eng.EvaluateDeviceChange("door-1", map[string]any{"contact": true})
	time.Sleep(50 * time.Millisecond)

	if !hub.received("automation_triggered") {
		t.Error("expected automation_triggered when one OR condition met")
	}
}

func TestEngine_MultiCondition_OR_AllFalse(t *testing.T) {
	eng, _, hub, _ := newTestEngine(t)

	rule := &AutomationRule{
		Name:    "OR: door OR window",
		Enabled: true,
		When: When{
			Operator: "or",
			Conditions: []When{
				{Type: "device_state", DeviceID: "door-1", Key: "contact", Change: "becomes", Value: true},
				{Type: "device_state", DeviceID: "window-1", Key: "contact", Change: "becomes", Value: true},
			},
		},
		Then: []ThenAction{},
	}
	if err := eng.Create(rule); err != nil {
		t.Fatalf("Create: %v", err)
	}

	// Neither condition met.
	eng.EvaluateDeviceChange("door-1", map[string]any{"contact": false})
	time.Sleep(50 * time.Millisecond)

	if hub.received("automation_triggered") {
		t.Error("did not expect automation_triggered when all OR conditions false")
	}
}

func TestMultiCondition_JSON_RoundTrip(t *testing.T) {
	original := When{
		Operator: "and",
		Conditions: []When{
			{Type: "device_state", DeviceID: "sensor-1", Key: "motion", Change: "becomes", Value: true},
			{Type: "device_state", DeviceID: "sensor-2", Key: "temperature", Change: "above", Value: 25.0},
		},
	}

	data, err := json.Marshal(original)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}

	var decoded When
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}

	if !decoded.IsGroup() {
		t.Error("decoded When should be a group")
	}
	if decoded.Operator != "and" {
		t.Errorf("operator = %q, want and", decoded.Operator)
	}
	if len(decoded.Conditions) != 2 {
		t.Errorf("conditions = %d, want 2", len(decoded.Conditions))
	}
	if decoded.Conditions[0].DeviceID != "sensor-1" {
		t.Errorf("first condition device = %q, want sensor-1", decoded.Conditions[0].DeviceID)
	}
}

func TestMultiCondition_Leaf_JSON_BackwardCompatible(t *testing.T) {
	// Old flat format should still unmarshal as a leaf.
	flatJSON := `{"type":"device_state","device_id":"sensor-1","key":"motion","change":"becomes","value":true}`

	var w When
	if err := json.Unmarshal([]byte(flatJSON), &w); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}

	if w.IsGroup() {
		t.Error("flat JSON should unmarshal as leaf, not group")
	}
	if w.Type != "device_state" {
		t.Errorf("type = %q, want device_state", w.Type)
	}
	if w.DeviceID != "sensor-1" {
		t.Errorf("device_id = %q, want sensor-1", w.DeviceID)
	}
}

// TestEngine_Update_DoesNotReFireOnDecreaseWhileAboveThreshold verifies that
// editing an automation whose condition is already true does not cause the next
// state change to re-fire when the condition remains satisfied (e.g. presence
// goes from 2→1 while the trigger is "above 0").
func TestEngine_Update_DoesNotReFireOnDecreaseWhileAboveThreshold(t *testing.T) {
	eng, _, hub, reg := newTestEngine(t)

	// Register the device with people_home = 2.
	if err := reg.Save(&registry.Device{
		ID:           "people-at-home",
		Name:         "People at home",
		Capabilities: []string{"people_home"},
		State:        map[string]any{"people_home": 2},
	}); err != nil {
		t.Fatalf("Save device: %v", err)
	}

	rule := &AutomationRule{
		Name:    "Someone home",
		Enabled: true,
		When:    When{Type: "device_state", DeviceID: "people-at-home", Key: "people_home", Change: "above", Value: 0},
		Then:    []ThenAction{{Type: "notify", Notify: &NotifyAction{Title: "home"}}},
	}
	if err := eng.Create(rule); err != nil {
		t.Fatalf("Create: %v", err)
	}

	// First trigger: 0→1 fires.
	eng.EvaluateDeviceChange("people-at-home", map[string]any{"people_home": 1})
	time.Sleep(50 * time.Millisecond)
	if !hub.received("automation_triggered") {
		t.Fatal("expected first trigger (0→1 above 0)")
	}

	// Now simulate an edit (Update) — this is what was happening on the hub.
	updated := &AutomationRule{
		ID:      rule.ID,
		Name:    "Someone home (edited)",
		Enabled: true,
		When:    When{Type: "device_state", DeviceID: "people-at-home", Key: "people_home", Change: "above", Value: 0},
		Then:    []ThenAction{{Type: "notify", Notify: &NotifyAction{Title: "home"}}},
	}
	// Set the device state to 2 (simulating both people home).
	if err := reg.Save(&registry.Device{
		ID:           "people-at-home",
		Name:         "People at home",
		Capabilities: []string{"people_home"},
		State:        map[string]any{"people_home": 2},
	}); err != nil {
		t.Fatalf("Save device: %v", err)
	}
	if err := eng.Update(updated); err != nil {
		t.Fatalf("Update: %v", err)
	}

	// Count events so far (should be exactly 1 from the first trigger).
	hub.mu.Lock()
	countAfterFirst := 0
	for _, e := range hub.events {
		if e == "automation_triggered" {
			countAfterFirst++
		}
	}
	hub.mu.Unlock()

	// Now people_home goes from 2→1. This should NOT fire because the
	// condition (people_home > 0) was already true before the edit.
	eng.EvaluateDeviceChange("people-at-home", map[string]any{"people_home": 1})
	time.Sleep(50 * time.Millisecond)

	hub.mu.Lock()
	countAfterSecond := 0
	for _, e := range hub.events {
		if e == "automation_triggered" {
			countAfterSecond++
		}
	}
	hub.mu.Unlock()

	if countAfterSecond > countAfterFirst {
		t.Fatal("automation re-fired after edit even though condition was already true (2→1, still above 0)")
	}
}
