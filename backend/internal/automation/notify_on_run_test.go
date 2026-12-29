package automation

import (
	"strings"
	"testing"
	"time"

	"github.com/doimus/backend/internal/registry"
)

func seedLamp(t *testing.T, reg *registry.Registry) {
	t.Helper()
	if err := reg.Save(&registry.Device{
		ID:           "lamp-1",
		Name:         "Kitchen lamp",
		Type:         registry.TypeLight,
		PluginID:     "t",
		Capabilities: []string{"on"},
		State:        map[string]any{"on": false},
	}); err != nil {
		t.Fatalf("seed lamp: %v", err)
	}
}

func TestAutomationRunBody(t *testing.T) {
	now := time.Date(2026, 12, 28, 18, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		trig *triggerInfo
		want string
	}{
		{"nil trigger", nil, "Ran"},
		{"device trigger", &triggerInfo{DeviceName: "Hallway Sensor", At: now}, "Ran — triggered by Hallway Sensor"},
		{"schedule trigger", &triggerInfo{At: now, Source: "schedule"}, "Ran — triggered by schedule"},
		{"sunrise trigger", &triggerInfo{At: now, Source: "sunrise"}, "Ran — triggered by sunrise"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := automationRunBody("Ran", tc.trig); got != tc.want {
				t.Fatalf("automationRunBody = %q; want %q", got, tc.want)
			}
		})
	}
}

func TestEngine_NotifyOnRunDefaultsOn(t *testing.T) {
	eng, _, _, reg := newTestEngine(t)
	seedLamp(t, reg)
	notified := make(chan [2]string, 1)
	eng.SetNotifier(func(n Notification) { notified <- [2]string{n.Title, n.Body} })

	rule := &AutomationRule{
		Name:    "Night lights",
		Enabled: true,
		When:    When{Type: "device_state", DeviceID: "sensor-1", Key: "motion", Change: "becomes", Value: true},
		Then:    []ThenAction{{DeviceIDs: []string{"lamp-1"}, State: map[string]any{"on": true}}},
	}
	if err := eng.Create(rule); err != nil {
		t.Fatalf("Create: %v", err)
	}
	eng.EvaluateDeviceChange("sensor-1", map[string]any{"motion": true})

	select {
	case got := <-notified:
		if got[0] != "Night lights" {
			t.Fatalf("title = %q; want rule name", got[0])
		}
		if !strings.HasPrefix(got[1], "Ran") {
			t.Fatalf("body = %q; want it to start with Ran", got[1])
		}
	case <-time.After(time.Second):
		t.Fatal("default-on run notification was never sent")
	}
}

func TestEngine_NotifyOnRunDisabled(t *testing.T) {
	eng, _, _, reg := newTestEngine(t)
	seedLamp(t, reg)
	notified := make(chan [2]string, 1)
	eng.SetNotifier(func(n Notification) { notified <- [2]string{n.Title, n.Body} })

	off := false
	rule := &AutomationRule{
		Name:        "Quiet automation",
		Enabled:     true,
		NotifyOnRun: &off,
		When:        When{Type: "device_state", DeviceID: "sensor-1", Key: "motion", Change: "becomes", Value: true},
		Then:        []ThenAction{{DeviceIDs: []string{"lamp-1"}, State: map[string]any{"on": true}}},
	}
	if err := eng.Create(rule); err != nil {
		t.Fatalf("Create: %v", err)
	}
	eng.EvaluateDeviceChange("sensor-1", map[string]any{"motion": true})

	select {
	case got := <-notified:
		t.Fatalf("notification sent despite notify_on_run=false: %v", got)
	case <-time.After(150 * time.Millisecond):
	}
}

func TestEngine_NotifyOnRunSkipsExplicitNotifyAction(t *testing.T) {
	eng, _, _, _ := newTestEngine(t)
	notified := make(chan [2]string, 2)
	eng.SetNotifier(func(n Notification) { notified <- [2]string{n.Title, n.Body} })

	rule := &AutomationRule{
		Name:    "Explicit notify",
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
			t.Fatalf("unexpected notification: %v", got)
		}
	case <-time.After(time.Second):
		t.Fatal("explicit notify action was never sent")
	}
	select {
	case extra := <-notified:
		t.Fatalf("automatic run notification duplicated the notify action: %v", extra)
	case <-time.After(150 * time.Millisecond):
	}
}

func TestEngine_NotifyOnRunSkipsReportStateAction(t *testing.T) {
	eng, _, _, reg := newTestEngine(t)
	seedLamp(t, reg)
	notified := make(chan [2]string, 2)
	eng.SetNotifier(func(n Notification) { notified <- [2]string{n.Title, n.Body} })

	rule := &AutomationRule{
		Name:    "Night report",
		Enabled: true,
		When:    When{Type: "device_state", DeviceID: "sensor-1", Key: "motion", Change: "becomes", Value: true},
		Then:    []ThenAction{{Type: "report_state", Report: &ReportStateAction{Key: "on", Value: false}}},
	}
	if err := eng.Create(rule); err != nil {
		t.Fatalf("Create: %v", err)
	}
	eng.EvaluateDeviceChange("sensor-1", map[string]any{"motion": true})

	select {
	case got := <-notified:
		if got[0] != "Night report" || got[1] != "Kitchen lamp" {
			t.Fatalf("expected the report push, got %v", got)
		}
	case <-time.After(time.Second):
		t.Fatal("report_state notification was never sent")
	}
	select {
	case extra := <-notified:
		t.Fatalf("automatic run notification duplicated report_state: %v", extra)
	case <-time.After(150 * time.Millisecond):
	}
}

func TestEngine_NotifyOnRunStartedAndFinished(t *testing.T) {
	eng, _, _, reg := newTestEngine(t)
	seedLamp(t, reg)
	notified := make(chan [2]string, 2)
	eng.SetNotifier(func(n Notification) { notified <- [2]string{n.Title, n.Body} })

	rule := &AutomationRule{
		Name:    "Long run",
		Enabled: true,
		When:    When{Type: "device_state", DeviceID: "sensor-1", Key: "motion", Change: "becomes", Value: true},
		Then: []ThenAction{
			{Type: "wait", Wait: &WaitAction{Seconds: 0}},
			{DeviceIDs: []string{"lamp-1"}, State: map[string]any{"on": true}},
		},
	}
	if err := eng.Create(rule); err != nil {
		t.Fatalf("Create: %v", err)
	}
	eng.EvaluateDeviceChange("sensor-1", map[string]any{"motion": true})

	select {
	case first := <-notified:
		if !strings.HasPrefix(first[1], "Started") {
			t.Fatalf("first body = %q; want Started", first[1])
		}
	case <-time.After(time.Second):
		t.Fatal("started notification was never sent")
	}
	select {
	case second := <-notified:
		if second[1] != "Finished" {
			t.Fatalf("second body = %q; want Finished", second[1])
		}
	case <-time.After(time.Second):
		t.Fatal("finished notification was never sent")
	}
}

func TestEngine_RunNotificationGateSuppressesAutomaticRunPush(t *testing.T) {
	eng, _, _, reg := newTestEngine(t)
	seedLamp(t, reg)
	notified := make(chan [2]string, 1)
	eng.SetNotifier(func(n Notification) { notified <- [2]string{n.Title, n.Body} })
	eng.SetRunNotificationGate(func() bool { return false })

	rule := &AutomationRule{
		Name:    "Night lights",
		Enabled: true,
		When:    When{Type: "device_state", DeviceID: "sensor-1", Key: "motion", Change: "becomes", Value: true},
		Then:    []ThenAction{{DeviceIDs: []string{"lamp-1"}, State: map[string]any{"on": true}}},
	}
	if err := eng.Create(rule); err != nil {
		t.Fatalf("Create: %v", err)
	}
	eng.EvaluateDeviceChange("sensor-1", map[string]any{"motion": true})

	select {
	case got := <-notified:
		t.Fatalf("run notification sent despite the hub-wide gate: %v", got)
	case <-time.After(150 * time.Millisecond):
	}
}

func TestEngine_RunNotificationGateLeavesExplicitNotifyActionAlone(t *testing.T) {
	eng, _, _, _ := newTestEngine(t)
	notified := make(chan [2]string, 1)
	eng.SetNotifier(func(n Notification) { notified <- [2]string{n.Title, n.Body} })
	eng.SetRunNotificationGate(func() bool { return false })

	rule := &AutomationRule{
		Name:    "Explicit notify",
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
			t.Fatalf("unexpected notification: %v", got)
		}
	case <-time.After(time.Second):
		t.Fatal("explicit notify action must still deliver when run notifications are off")
	}
}

func TestEngine_NotifyOnRunFailed(t *testing.T) {
	eng, _, _, _ := newTestEngine(t)
	notified := make(chan [2]string, 1)
	eng.SetNotifier(func(n Notification) { notified <- [2]string{n.Title, n.Body} })

	rule := &AutomationRule{
		Name:    "Broken",
		Enabled: true,
		When:    When{Type: "device_state", DeviceID: "sensor-1", Key: "motion", Change: "becomes", Value: true},
		Then:    []ThenAction{{DeviceIDs: []string{"missing-device"}, State: map[string]any{"on": true}}},
	}
	if err := eng.Create(rule); err != nil {
		t.Fatalf("Create: %v", err)
	}
	eng.EvaluateDeviceChange("sensor-1", map[string]any{"motion": true})

	select {
	case got := <-notified:
		if !strings.HasPrefix(got[1], "Failed:") {
			t.Fatalf("body = %q; want Failed prefix", got[1])
		}
	case <-time.After(time.Second):
		t.Fatal("failure notification was never sent")
	}
}
