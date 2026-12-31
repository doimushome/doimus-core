package automation

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"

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

func TestDescribeTrigger(t *testing.T) {
	cases := []struct {
		name string
		trig *triggerInfo
		want string
	}{
		{"nil trigger", nil, "Run manually"},
		{"schedule trigger", &triggerInfo{Source: "schedule"}, "Scheduled"},
		{"sunrise trigger", &triggerInfo{Source: "sunrise"}, "At sunrise"},
		{"sunset trigger", &triggerInfo{Source: "sunset"}, "At sunset"},
		{"motion device", &triggerInfo{DeviceName: "Hallway Sensor", Key: "motion", Value: "true"}, "Hallway Sensor detected motion"},
		{"contact opened", &triggerInfo{DeviceName: "Front Door", Key: "contact", Value: "true"}, "Front Door opened"},
		{"everyone left", &triggerInfo{DeviceName: "People at home", Key: "people_home", Value: "0"}, "Everyone left"},
		{"someone arrived", &triggerInfo{DeviceName: "People at home", Key: "people_home", Value: "1"}, "Someone arrived"},
		{"no key", &triggerInfo{DeviceName: "Hallway Sensor"}, "Hallway Sensor"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := describeTrigger("en", tc.trig); got != tc.want {
				t.Fatalf("describeTrigger = %q; want %q", got, tc.want)
			}
		})
	}
	if got := describeTrigger("it", &triggerInfo{Source: "schedule"}); got != "Pianificata" {
		t.Fatalf("describeTrigger(it) = %q; want Pianificata", got)
	}
}

func TestDescribeStateChange(t *testing.T) {
	cases := []struct {
		name      string
		state     map[string]any
		wantOp    string
		wantParam string
	}{
		{"close blind", map[string]any{"position": 0}, "closed", ""},
		{"open blind", map[string]any{"position": 100}, "opened", ""},
		{"half blind", map[string]any{"position": 50}, "set_position", "50"},
		{"light on", map[string]any{"on": true}, "turned_on", ""},
		{"light off", map[string]any{"on": false}, "turned_off", ""},
		{"light dimmed on", map[string]any{"on": true, "brightness": 20}, "turned_on_at", "20"},
		{"lock", map[string]any{"locked": true}, "locked", ""},
		{"unlock", map[string]any{"locked": false}, "unlocked", ""},
		{"brightness only", map[string]any{"brightness": 60}, "set_brightness", "60"},
		{"target temp", map[string]any{"target_temp": 21.0}, "set_temp", "21"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			op, param := describeStateChange(tc.state)
			if op != tc.wantOp || param != tc.wantParam {
				t.Fatalf("describeStateChange = (%q, %q); want (%q, %q)", op, param, tc.wantOp, tc.wantParam)
			}
		})
	}
}

func TestEngine_RunNotificationBodySummarizesActions(t *testing.T) {
	eng, _, _, reg := newTestEngine(t)
	seedLamp(t, reg)
	for _, blind := range []struct {
		id   string
		name string
	}{
		{"blind-a", "Blind 1"},
		{"blind-b", "Blind 2"},
		{"blind-c", "Blind 3"},
		{"blind-d", "Blind 4"},
	} {
		if err := reg.Save(&registry.Device{
			ID:           blind.id,
			Name:         blind.name,
			Type:         registry.TypeBlind,
			PluginID:     "t",
			Capabilities: []string{"position"},
			State:        map[string]any{"position": 100},
		}); err != nil {
			t.Fatalf("seed blind: %v", err)
		}
	}

	single := &AutomationRule{
		ID:   "r-single",
		Name: "Blinders Morning",
		Then: []ThenAction{
			{DeviceIDs: []string{"lamp-1"}, State: map[string]any{"on": true}},
		},
	}
	if got := eng.runNotificationBody("en", single, &triggerInfo{Source: "schedule"}); got != "Turned on Kitchen lamp · Scheduled" {
		t.Fatalf("single body = %q", got)
	}

	blinds := &AutomationRule{
		ID:   "r-blinds",
		Name: "Blinders Morning",
		Then: []ThenAction{
			{DeviceIDs: []string{"blind-a"}, State: map[string]any{"position": 0}},
			{DeviceIDs: []string{"blind-b"}, State: map[string]any{"position": 0}},
			{DeviceIDs: []string{"blind-c"}, State: map[string]any{"position": 0}},
			{DeviceIDs: []string{"blind-d"}, State: map[string]any{"position": 0}},
		},
	}
	if got := eng.runNotificationBody("en", blinds, &triggerInfo{Source: "schedule"}); got != "Closed Blind 1, Blind 2, Blind 3 +1 more · Scheduled" {
		t.Fatalf("collapsed body = %q", got)
	}
	if got := eng.runNotificationBody("it", blinds, &triggerInfo{Source: "schedule"}); got != "Chiuso: Blind 1, Blind 2, Blind 3 +1 altri · Pianificata" {
		t.Fatalf("italian body = %q", got)
	}
}

func TestEngine_RunNotificationTargetsFirstDevice(t *testing.T) {
	eng, _, _, reg := newTestEngine(t)
	seedAlarm(t, reg)

	notified := make(chan Notification, 1)
	eng.SetNotifier(func(n Notification) { notified <- n })

	rule := &AutomationRule{
		Name: "Everyone left → arm alarm",
		Then: []ThenAction{{
			DeviceIDs: []string{"alarm-1"},
			State:     map[string]any{"on": true},
		}},
	}
	eng.notifyRuleRun(rule, "Turned on Alarm Panel · Everyone left")

	select {
	case got := <-notified:
		if got.DeviceID != "alarm-1" {
			t.Fatalf("DeviceID = %q; want alarm-1", got.DeviceID)
		}
	case <-time.After(time.Second):
		t.Fatal("run notification was not sent")
	}
}

func TestEngine_RunNotificationUsesLanguageProvider(t *testing.T) {
	eng, _, _, reg := newTestEngine(t)
	seedLamp(t, reg)
	eng.SetLanguageProvider(func() string { return "it" })
	notified := make(chan [2]string, 1)
	eng.SetNotifier(func(n Notification) { notified <- [2]string{n.Title, n.Body} })

	rule := &AutomationRule{
		Name:    "Luci serali",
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
		if got[1] != "Acceso: Kitchen lamp · sensor-1 ha rilevato movimento" {
			t.Fatalf("body = %q; want Italian action summary + trigger", got[1])
		}
	case <-time.After(time.Second):
		t.Fatal("run notification was never sent")
	}
}

func TestEngine_RunNotificationAllLanguagesFormatCleanly(t *testing.T) {
	eng, _, _, reg := newTestEngine(t)
	seedLamp(t, reg)
	if err := reg.Save(&registry.Device{
		ID: "blind-a", Name: "Blind 1", Type: registry.TypeBlind,
		PluginID: "t", Capabilities: []string{"position"},
		State: map[string]any{"position": 100},
	}); err != nil {
		t.Fatalf("seed blind: %v", err)
	}
	rule := &AutomationRule{
		ID: "r-loc",
		Then: []ThenAction{
			{DeviceIDs: []string{"blind-a"}, State: map[string]any{"position": 0}},
			{DeviceIDs: []string{"lamp-1"}, State: map[string]any{"on": true, "brightness": 20}},
		},
	}
	trig := &triggerInfo{DeviceName: "Hallway Sensor", Key: "motion", Value: "true"}
	for _, lang := range []string{"en", "it", "de", "es", "fr", "nl", "ru", "ja", "zh"} {
		body := eng.runNotificationBody(lang, rule, trig)
		if body == "" || strings.Contains(body, "%!") || !utf8.ValidString(body) {
			t.Errorf("%s: malformed body %q", lang, body)
		}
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
		if got[1] != "Turned on Kitchen lamp · sensor-1 detected motion" {
			t.Fatalf("body = %q; want action summary + trigger", got[1])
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
		if second[1] != "Finished · Turned on Kitchen lamp" {
			t.Fatalf("second body = %q; want Finished + action summary", second[1])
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
