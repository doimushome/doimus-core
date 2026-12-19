package automation

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/doimus/backend/internal/registry"
)

// TestEngine_ConditionsBlockAndAllow verifies that a rule only executes when its
// conditions hold — the "at T if condition" case. The condition reads a device
// other than the trigger, so it also covers the registry-lookup fallback.
func TestEngine_ConditionsBlockAndAllow(t *testing.T) {
	eng, _, hub, reg := newTestEngine(t)

	if err := reg.Save(&registry.Device{ID: "light-1", Name: "L1", Type: registry.TypeLight, PluginID: "t", State: map[string]any{"on": false}}); err != nil {
		t.Fatalf("seed light-1: %v", err)
	}
	if err := reg.Save(&registry.Device{ID: "light-2", Name: "L2", Type: registry.TypeLight, PluginID: "t", State: map[string]any{"on": false}}); err != nil {
		t.Fatalf("seed light-2: %v", err)
	}

	rule := &AutomationRule{
		Name:    "Motion if light-1 on",
		Enabled: true,
		When:    When{Type: "device_state", DeviceID: "sensor-1", Key: "motion", Change: "becomes", Value: true},
		Conditions: []When{
			{Type: "device_state", DeviceID: "light-1", Key: "on", Change: "becomes", Value: true},
		},
		Then: []ThenAction{{DeviceIDs: []string{"light-2"}, State: map[string]any{"on": true}}},
	}
	if err := eng.Create(rule); err != nil {
		t.Fatalf("Create: %v", err)
	}

	// Condition false → must not fire.
	eng.EvaluateDeviceChange("sensor-1", map[string]any{"motion": true})
	time.Sleep(50 * time.Millisecond)
	if hub.received("automation_triggered") {
		t.Fatal("rule fired while its condition was false")
	}

	// Make the condition true → must fire.
	if _, err := reg.UpdateState("light-1", map[string]any{"on": true}); err != nil {
		t.Fatalf("update light-1: %v", err)
	}
	eng.EvaluateDeviceChange("sensor-1", map[string]any{"motion": true})
	time.Sleep(50 * time.Millisecond)
	if !hub.received("automation_triggered") {
		t.Fatal("rule did not fire once its condition held")
	}
}

// TestEvalConditions covers the AND semantics and the empty-list case directly,
// which is also what the scheduled (cron) path evaluates.
func TestEvalConditions(t *testing.T) {
	eng, _, _, reg := newTestEngine(t)
	if err := reg.Save(&registry.Device{ID: "light-1", Name: "L1", Type: registry.TypeLight, PluginID: "t", State: map[string]any{"on": true}}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	conds := []When{{Type: "device_state", DeviceID: "light-1", Key: "on", Change: "becomes", Value: true}}
	if !eng.evalConditions(conds, &evalContext{}) {
		t.Error("expected conditions to hold when light is on")
	}
	conds[0].Value = false
	if eng.evalConditions(conds, &evalContext{}) {
		t.Error("expected conditions to fail when the value does not match")
	}
	if !eng.evalConditions(nil, &evalContext{}) {
		t.Error("empty conditions must be satisfied")
	}
}

// TestEngine_NotifyAction verifies a notify action reaches the configured notifier.
func TestEngine_NotifyAction(t *testing.T) {
	eng, _, _, _ := newTestEngine(t)

	notified := make(chan [2]string, 1)
	eng.SetNotifier(func(title, body string) { notified <- [2]string{title, body} })

	rule := &AutomationRule{
		Name:    "Alert",
		Enabled: true,
		When:    When{Type: "device_state", DeviceID: "sensor-1", Key: "motion", Change: "becomes", Value: true},
		Then:    []ThenAction{{Type: "notify", Notify: &NotifyAction{Title: "Motion", Body: "Kitchen"}}},
	}
	if err := eng.Create(rule); err != nil {
		t.Fatalf("Create: %v", err)
	}

	eng.EvaluateDeviceChange("sensor-1", map[string]any{"motion": true})

	select {
	case got := <-notified:
		if got[0] != "Motion" || got[1] != "Kitchen" {
			t.Fatalf("notifier got %q / %q", got[0], got[1])
		}
	case <-time.After(time.Second):
		t.Fatal("notifier was never called")
	}
}

// TestExecuteWait covers the zero case and cancellation.
func TestExecuteWait(t *testing.T) {
	eng, _, _, _ := newTestEngine(t)

	if err := eng.executeWait(context.Background(), ThenAction{Type: "wait", Wait: &WaitAction{Seconds: 0}}); err != nil {
		t.Fatalf("zero-second wait should be a no-op: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := eng.executeWait(ctx, ThenAction{Type: "wait", Wait: &WaitAction{Seconds: 60}}); err == nil {
		t.Fatal("expected a cancelled wait to return an error promptly")
	}
}

// TestRule_ConditionsAndActionsJSONRoundTrip verifies the new fields persist.
func TestRule_ConditionsAndActionsJSONRoundTrip(t *testing.T) {
	rule := &AutomationRule{
		ID:      "r1",
		Name:    "n",
		Enabled: true,
		When:    When{Type: "time", Time: "22:00"},
		Conditions: []When{
			{Type: "device_state", DeviceID: "d1", Key: "on", Change: "becomes", Value: true},
		},
		Then: []ThenAction{
			{Type: "notify", Notify: &NotifyAction{Title: "T", Body: "B"}},
			{Type: "wait", Wait: &WaitAction{Seconds: 30}},
		},
	}

	data, err := json.Marshal(rule)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var got AutomationRule
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(got.Conditions) != 1 || got.Conditions[0].DeviceID != "d1" {
		t.Fatalf("conditions lost: %+v", got.Conditions)
	}
	if len(got.Then) != 2 || got.Then[0].Type != "notify" || got.Then[0].Notify == nil || got.Then[0].Notify.Title != "T" {
		t.Fatalf("notify action lost: %+v", got.Then)
	}
	if got.Then[1].Wait == nil || got.Then[1].Wait.Seconds != 30 {
		t.Fatalf("wait action lost: %+v", got.Then[1])
	}

	// Empty conditions must be omitted from the JSON.
	empty, _ := json.Marshal(&AutomationRule{Name: "x", When: When{Type: "time", Time: "08:00"}})
	if strings.Contains(string(empty), "\"conditions\"") {
		t.Fatalf("empty conditions should be omitted: %s", empty)
	}
}
