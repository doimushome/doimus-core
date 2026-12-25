package automation

import (
	"testing"
	"time"

	"github.com/doimus/backend/internal/registry"
)

// fakeTimer is a manual timerHandle so for_minutes tests can fire deterministically.
type fakeTimer struct {
	stopped bool
}

func (f *fakeTimer) Stop() bool {
	wasStopped := f.stopped
	f.stopped = true
	return !wasStopped
}

func TestEngine_ForMinutes_WaitsBeforeFiring(t *testing.T) {
	eng, _, _, _ := newTestEngine(t)
	notified := make(chan [2]string, 2)
	eng.SetNotifier(func(title, body string) { notified <- [2]string{title, body} })

	var delay time.Duration
	var fire func()
	eng.afterFunc = func(d time.Duration, f func()) timerHandle {
		delay = d
		fire = f
		return &fakeTimer{}
	}

	rule := &AutomationRule{
		Name:    "Door open",
		Enabled: true,
		When:    When{Type: "device_state", DeviceID: "sensor-1", Key: "contact", Change: "becomes", Value: true, ForMinutes: 10},
		Then:    []ThenAction{{Type: "notify", Notify: &NotifyAction{Title: "open", Body: "open"}}},
	}
	if err := eng.Create(rule); err != nil {
		t.Fatalf("Create: %v", err)
	}

	eng.EvaluateDeviceChange("sensor-1", map[string]any{"contact": true})
	if fire == nil {
		t.Fatal("timer was never armed")
	}
	if delay != 10*time.Minute {
		t.Fatalf("delay = %v; want 10m", delay)
	}
	select {
	case got := <-notified:
		t.Fatalf("fired before the hold elapsed: %v", got)
	default:
	}

	fire()
	select {
	case got := <-notified:
		if got[0] != "open" {
			t.Fatalf("notify title = %q; want open", got[0])
		}
	case <-time.After(time.Second):
		t.Fatal("rule never fired after the hold elapsed")
	}
}

func TestEngine_ForMinutes_CancelledWhenConditionClears(t *testing.T) {
	eng, _, _, _ := newTestEngine(t)
	notified := make(chan [2]string, 1)
	eng.SetNotifier(func(title, body string) { notified <- [2]string{title, body} })

	var fire func()
	timer := &fakeTimer{}
	eng.afterFunc = func(d time.Duration, f func()) timerHandle {
		fire = f
		return timer
	}

	rule := &AutomationRule{
		Name:    "Door open",
		Enabled: true,
		When:    When{Type: "device_state", DeviceID: "sensor-1", Key: "contact", Change: "becomes", Value: true, ForMinutes: 10},
		Then:    []ThenAction{{Type: "notify", Notify: &NotifyAction{Title: "open"}}},
	}
	if err := eng.Create(rule); err != nil {
		t.Fatalf("Create: %v", err)
	}

	eng.EvaluateDeviceChange("sensor-1", map[string]any{"contact": true})
	if timer.stopped {
		t.Fatal("arm should not stop the timer yet")
	}
	eng.EvaluateDeviceChange("sensor-1", map[string]any{"contact": false})
	if !timer.stopped {
		t.Fatal("expected the pending timer to be stopped when the condition clears")
	}
	fire()
	select {
	case got := <-notified:
		t.Fatalf("cancelled rule still fired: %v", got)
	case <-time.After(150 * time.Millisecond):
	}
}

func TestEngine_CooldownBlocksRepeatFire(t *testing.T) {
	eng, _, _, _ := newTestEngine(t)
	notified := make(chan [2]string, 3)
	eng.SetNotifier(func(title, body string) { notified <- [2]string{title, body} })

	rule := &AutomationRule{
		Name:            "Motion alert",
		Enabled:         true,
		When:            When{Type: "device_state", DeviceID: "sensor-1", Key: "motion", Change: "any"},
		Then:            []ThenAction{{Type: "notify", Notify: &NotifyAction{Title: "motion"}}},
		CooldownMinutes: 1,
	}
	if err := eng.Create(rule); err != nil {
		t.Fatalf("Create: %v", err)
	}

	eng.EvaluateDeviceChange("sensor-1", map[string]any{"motion": true})
	select {
	case <-notified:
	case <-time.After(time.Second):
		t.Fatal("first fire missing")
	}

	eng.EvaluateDeviceChange("sensor-1", map[string]any{"motion": true})
	select {
	case got := <-notified:
		t.Fatalf("second fire happened inside the cooldown: %v", got)
	case <-time.After(150 * time.Millisecond):
	}

	// Age the last fire past the cooldown and confirm the rule can fire again.
	eng.runtimeMu.Lock()
	eng.lastFired[rule.ID] = time.Now().Add(-2 * time.Minute)
	eng.runtimeMu.Unlock()

	eng.EvaluateDeviceChange("sensor-1", map[string]any{"motion": true})
	select {
	case <-notified:
	case <-time.After(time.Second):
		t.Fatal("rule did not fire after cooldown elapsed")
	}
}

func TestEngine_NotifyInterpolatesTriggerValues(t *testing.T) {
	eng, _, _, reg := newTestEngine(t)
	if err := reg.Save(&registry.Device{
		ID:           "sensor-1",
		Name:         "Front door",
		Type:         registry.TypeSensor,
		Capabilities: []string{"temperature"},
		State:        map[string]any{"temperature": 21.5},
	}); err != nil {
		t.Fatalf("Save device: %v", err)
	}

	notified := make(chan [2]string, 1)
	eng.SetNotifier(func(title, body string) { notified <- [2]string{title, body} })

	rule := &AutomationRule{
		Name:    "Warm room",
		Enabled: true,
		When:    When{Type: "device_state", DeviceID: "sensor-1", Key: "temperature", Change: "above", Value: 20.0},
		Then: []ThenAction{{
			Type: "notify",
			Notify: &NotifyAction{
				Title: "{{device}} is {{value}}",
				Body:  "{{rule}} saw {{key}} on {{device}} at {{time}}",
			},
		}},
	}
	if err := eng.Create(rule); err != nil {
		t.Fatalf("Create: %v", err)
	}

	eng.EvaluateDeviceChange("sensor-1", map[string]any{"temperature": 21.5})
	select {
	case got := <-notified:
		if got[0] != "Front door is 21.5" {
			t.Fatalf("interpolated title = %q; want %q", got[0], "Front door is 21.5")
		}
		if want := "Warm room saw temperature on Front door at "; len(got[1]) < len(want) || got[1][:len(want)] != want {
			t.Fatalf("interpolated body = %q; want prefix %q plus HH:MM", got[1], want)
		}
	case <-time.After(time.Second):
		t.Fatal("notifier never called")
	}
}

func TestEngine_TriggerWaitMinutes_ImmediateLeafWins(t *testing.T) {
	eng, _, _, _ := newTestEngine(t)
	w := &When{
		Operator: "or",
		Conditions: []When{
			{Type: "device_state", DeviceID: "sensor-1", Key: "contact", Change: "becomes", Value: true, ForMinutes: 10},
			{Type: "device_state", DeviceID: "sensor-1", Key: "motion", Change: "becomes", Value: true},
		},
	}
	ctx := &evalContext{deviceID: "sensor-1", states: map[string]map[string]any{"sensor-1": {"contact": true, "motion": true}}}
	if got := eng.triggerWaitMinutes(w, ctx, "sensor-1", nil); got != 0 {
		t.Fatalf("triggerWaitMinutes = %d; want 0 when an immediate leaf is satisfied", got)
	}
}
