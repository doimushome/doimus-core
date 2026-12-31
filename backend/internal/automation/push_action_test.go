package automation

import (
	"testing"
	"time"

	"github.com/doimus/backend/internal/registry"
)

func seedAlarm(t *testing.T, reg *registry.Registry) {
	t.Helper()
	if err := reg.Save(&registry.Device{
		ID:           "alarm-1",
		Name:         "Alarm",
		Type:         registry.TypeAlarmPanel,
		PluginID:     "t",
		Capabilities: []string{"on", "selected_mode", "alarm"},
		State:        map[string]any{"on": false, "selected_mode": "away", "alarm": false},
	}); err != nil {
		t.Fatalf("seed alarm: %v", err)
	}
}

// TestEngine_NotifyActionButton_AwayArmsOnce is the end-to-end rule: everyone
// away for 5 minutes while the alarm is off sends one notification carrying one
// action button, and consuming that button's token arms the alarm exactly once.
func TestEngine_NotifyActionButton_AwayArmsOnce(t *testing.T) {
	eng, _, _, reg := newTestEngine(t)
	seedAlarm(t, reg)
	fwd := &fakeForwarder{}
	eng.SetCommandForwarder(fwd)

	notified := make(chan Notification, 4)
	eng.SetNotifier(func(n Notification) { notified <- n })

	var fire func()
	timer := &fakeTimer{}
	eng.afterFunc = func(d time.Duration, f func()) timerHandle {
		fire = f
		return timer
	}

	rule := &AutomationRule{
		Name:    "Arm the alarm when you leave",
		Enabled: true,
		When:    When{Type: "device_state", DeviceID: "people-at-home", Key: "people_home", Change: "becomes", Value: 0, ForMinutes: 5},
		Conditions: []When{
			{Type: "device_state", DeviceID: "alarm-1", Key: "on", Change: "becomes", Value: false},
		},
		Then: []ThenAction{{Type: "notify", Notify: &NotifyAction{
			Title: "Arm the alarm?",
			Body:  "Nobody has been home for 5 minutes and the alarm is off.",
			Actions: []NotifyActionButton{
				{Title: "Arm the alarm", DeviceIDs: []string{"alarm-1"}, State: map[string]any{"on": true}},
			},
		}}},
	}
	if err := eng.Create(rule); err != nil {
		t.Fatalf("Create: %v", err)
	}

	eng.EvaluateDeviceChange("people-at-home", map[string]any{"people_home": 0})
	if fire == nil {
		t.Fatal("for_minutes timer was never armed")
	}

	// A duplicate update for the same satisfied state must not re-arm a second
	// hold: that is what would deliver the push twice.
	eng.EvaluateDeviceChange("people-at-home", map[string]any{"people_home": 0})
	select {
	case got := <-notified:
		t.Fatalf("fired before the hold elapsed: %+v", got)
	default:
	}

	fire()
	var first Notification
	select {
	case first = <-notified:
		if first.Title != "Arm the alarm?" {
			t.Fatalf("title = %q; want Arm the alarm?", first.Title)
		}
		if first.DeviceID != "alarm-1" {
			t.Fatalf("deviceId = %q; want alarm-1", first.DeviceID)
		}
	case <-time.After(time.Second):
		t.Fatal("rule never fired after the hold elapsed")
	}

	// The same satisfied state re-evaluated after firing must not arm a new hold.
	eng.EvaluateDeviceChange("people-at-home", map[string]any{"people_home": 0})
	select {
	case extra := <-notified:
		t.Fatalf("duplicate notification sent: %+v", extra)
	case <-time.After(150 * time.Millisecond):
	}
	// And the already-fired rule must not send anything on a stale timer call.
	fire()
	select {
	case extra := <-notified:
		t.Fatalf("duplicate notification sent after stale timer: %+v", extra)
	case <-time.After(150 * time.Millisecond):
	}

	if len(first.Actions) != 1 {
		t.Fatalf("actions = %+v; want 1 button", first.Actions)
	}
	btn := first.Actions[0]
	if btn.Title != "Arm the alarm" || btn.Token == "" {
		t.Fatalf("button = %+v; want title and token", btn)
	}

	if err := eng.ConsumePushAction(btn.Token); err != nil {
		t.Fatalf("ConsumePushAction: %v", err)
	}
	alarm, err := reg.GetByID("alarm-1")
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if alarm.State["on"] != true {
		t.Fatalf("alarm on = %v; want true", alarm.State["on"])
	}
	if fwd.calls["alarm-1"]["on"] != true {
		t.Fatalf("forwarded state = %+v; want on=true", fwd.calls)
	}

	// The token is single-use: a second tap or retried request must not act.
	if err := eng.ConsumePushAction(btn.Token); err == nil {
		t.Fatal("consuming the same token twice succeeded; it must be single-use")
	}
}

// TestEngine_NotifyActionButton_ConditionFalseSkips verifies the alarm-off
// condition is re-checked when the hold elapses: arming the alarm during the
// five minutes suppresses the push.
func TestEngine_NotifyActionButton_ConditionFalseSkips(t *testing.T) {
	eng, _, _, reg := newTestEngine(t)
	seedAlarm(t, reg)
	notified := make(chan Notification, 2)
	eng.SetNotifier(func(n Notification) { notified <- n })

	var fire func()
	eng.afterFunc = func(d time.Duration, f func()) timerHandle {
		fire = f
		return &fakeTimer{}
	}

	rule := &AutomationRule{
		Name:    "Arm the alarm when you leave",
		Enabled: true,
		When:    When{Type: "device_state", DeviceID: "people-at-home", Key: "people_home", Change: "becomes", Value: 0, ForMinutes: 5},
		Conditions: []When{
			{Type: "device_state", DeviceID: "alarm-1", Key: "on", Change: "becomes", Value: false},
		},
		Then: []ThenAction{{Type: "notify", Notify: &NotifyAction{
			Title:   "Arm the alarm?",
			Actions: []NotifyActionButton{{Title: "Arm", DeviceIDs: []string{"alarm-1"}, State: map[string]any{"on": true}}},
		}}},
	}
	if err := eng.Create(rule); err != nil {
		t.Fatalf("Create: %v", err)
	}

	eng.EvaluateDeviceChange("people-at-home", map[string]any{"people_home": 0})
	if fire == nil {
		t.Fatal("timer was never armed")
	}
	// The alarm gets armed while the hold is in flight.
	if _, err := reg.UpdateState("alarm-1", map[string]any{"on": true}); err != nil {
		t.Fatalf("UpdateState: %v", err)
	}
	fire()
	select {
	case got := <-notified:
		t.Fatalf("notified while alarm was already armed: %+v", got)
	case <-time.After(150 * time.Millisecond):
	}
}
