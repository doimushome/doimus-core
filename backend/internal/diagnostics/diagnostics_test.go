package diagnostics

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/doimus/backend/internal/plugin"
	"github.com/doimus/backend/internal/registry"
)

func ruleRow(t *testing.T, id, name string, rule registry.AutomationRule) registry.AutomationRow {
	t.Helper()
	rule.ID = id
	rule.Name = name
	raw, err := json.Marshal(rule)
	if err != nil {
		t.Fatalf("marshal rule: %v", err)
	}
	return registry.AutomationRow{ID: id, Name: name, Enabled: true, Data: string(raw), CreatedAt: time.Now()}
}

func testDevices() []*registry.Device {
	return []*registry.Device{
		{
			ID:           "motion-1",
			Name:         "Hall motion",
			Type:         "sensor",
			PluginID:     "p-1",
			Capabilities: []string{"motion", "battery"},
			State:        map[string]any{"motion": false, "battery": 90},
		},
		{
			ID:           "lamp-1",
			Name:         "Hall lamp",
			Type:         "light",
			PluginID:     "p-1",
			Capabilities: []string{"on", "brightness"},
			State:        map[string]any{"on": false},
		},
		{ID: "people-at-home", Name: "People at home", Type: "sensor", State: map[string]any{"people_home": 1}},
	}
}

func testPlugins() []*plugin.Plugin {
	return []*plugin.Plugin{
		{ID: "p-1", PackageName: "doimus-test", DisplayName: "Test plugin", Status: "running"},
	}
}

func analyze(devices []*registry.Device, plugins []*plugin.Plugin, rows []registry.AutomationRow, err error) Report {
	return Analyze(Input{Devices: devices, Plugins: plugins, Rows: rows, RulesErr: err})
}

func codes(report Report) []string {
	out := make([]string, 0, len(report.Issues))
	for _, issue := range report.Issues {
		out = append(out, issue.Code)
	}
	return out
}

func TestRunHealthy(t *testing.T) {
	rule := registry.AutomationRule{
		When: registry.When{Type: "device_state", DeviceID: "motion-1", Key: "motion", Change: "becomes", Value: true},
		Then: []registry.ThenAction{{DeviceIDs: []string{"lamp-1"}, State: map[string]any{"on": true}}},
	}
	report := analyze(testDevices(), testPlugins(), []registry.AutomationRow{ruleRow(t, "a-1", "Hall light", rule)}, nil)
	if report.Status != "healthy" || len(report.Issues) != 0 {
		t.Fatalf("report = %+v", report)
	}
	if report.AutomationsChecked != 1 || report.DevicesChecked != 3 || report.PluginsChecked != 1 {
		t.Fatalf("counts = %d/%d/%d", report.AutomationsChecked, report.DevicesChecked, report.PluginsChecked)
	}
}

func TestMissingDeviceInTriggerConditionAndAction(t *testing.T) {
	rule := registry.AutomationRule{
		When:       registry.When{Type: "device_state", DeviceID: "gone-1", Key: "motion", Change: "any"},
		Conditions: []registry.When{{Type: "device_state", DeviceID: "gone-2", Key: "on", Change: "becomes", Value: true}},
		Then:       []registry.ThenAction{{DeviceIDs: []string{"gone-3"}, State: map[string]any{"on": true}}},
	}
	report := analyze(testDevices(), testPlugins(), []registry.AutomationRow{ruleRow(t, "a-1", "Broken rule", rule)}, nil)
	if report.Status != "warning" || len(report.Issues) != 3 {
		t.Fatalf("report = %+v", report)
	}
	for _, id := range []string{"gone-1", "gone-2", "gone-3"} {
		found := false
		for _, issue := range report.Issues {
			if issue.Code == "missing_device" && strings.Contains(issue.Message, id) {
				found = true
			}
		}
		if !found {
			t.Fatalf("missing_device issue for %s not found: %+v", id, report.Issues)
		}
	}
}

func TestUnknownKeysOnDirectDevice(t *testing.T) {
	rule := registry.AutomationRule{
		When: registry.When{Type: "device_state", DeviceID: "motion-1", Key: "contact", Change: "any"},
		Then: []registry.ThenAction{{DeviceIDs: []string{"lamp-1"}, State: map[string]any{"color_temp": 3000}}},
	}
	report := analyze(testDevices(), testPlugins(), []registry.AutomationRow{ruleRow(t, "a-1", "Wrong keys", rule)}, nil)
	if len(report.Issues) != 2 || strings.Join(codes(report), ",") != "unknown_key,unknown_key" {
		t.Fatalf("issues = %+v", report.Issues)
	}
}

func TestDeviceTypeTargets(t *testing.T) {
	missing := registry.AutomationRule{
		When: registry.When{Type: "device_state", DeviceType: "vacuum", Key: "on", Change: "any"},
		Then: []registry.ThenAction{{DeviceType: "vacuum", State: map[string]any{"on": true}}},
	}
	report := analyze(testDevices(), testPlugins(), []registry.AutomationRow{ruleRow(t, "a-1", "Missing type", missing)}, nil)
	if len(report.Issues) != 2 || strings.Join(codes(report), ",") != "missing_device_type,missing_device_type" {
		t.Fatalf("issues = %+v", report.Issues)
	}

	unknownKey := registry.AutomationRule{
		When: registry.When{Type: "device_state", DeviceType: "light", Key: "color_temp", Change: "any"},
		Then: []registry.ThenAction{{DeviceType: "light", State: map[string]any{"color_temp": 3000}}},
	}
	report = analyze(testDevices(), testPlugins(), []registry.AutomationRow{ruleRow(t, "a-2", "Unknown type key", unknownKey)}, nil)
	if len(report.Issues) != 2 || strings.Join(codes(report), ",") != "unknown_key,unknown_key" {
		t.Fatalf("issues = %+v", report.Issues)
	}
	for _, issue := range report.Issues {
		if !strings.Contains(issue.Message, `device type "light"`) {
			t.Fatalf("unexpected issue: %+v", issue)
		}
	}

	valid := registry.AutomationRule{
		When: registry.When{Type: "device_state", DeviceType: "light", Key: "on", Change: "any"},
		Then: []registry.ThenAction{{DeviceType: "light", State: map[string]any{"on": true}}},
	}
	report = analyze(testDevices(), testPlugins(), []registry.AutomationRow{ruleRow(t, "a-3", "Valid type", valid)}, nil)
	if len(report.Issues) != 0 {
		t.Fatalf("issues = %+v", report.Issues)
	}
}

func TestCorruptAutomationIsCritical(t *testing.T) {
	rows := []registry.AutomationRow{{ID: "bad-1", Name: "Broken JSON", Data: "{not json", CreatedAt: time.Now()}}
	report := analyze(testDevices(), testPlugins(), rows, nil)
	if report.Status != "critical" || strings.Join(codes(report), ",") != "automation_corrupt" {
		t.Fatalf("report = %+v", report)
	}
}

func TestAutomationStoreErrorIsReported(t *testing.T) {
	report := analyze(testDevices(), testPlugins(), nil, errors.New("db closed"))
	if report.Status != "critical" || strings.Join(codes(report), ",") != "automations_unreadable" {
		t.Fatalf("report = %+v", report)
	}
}

func TestOrphanedDeviceAndPluginError(t *testing.T) {
	devices := append(testDevices(), &registry.Device{
		ID: "leftover-1", Name: "Leftover sensor", Type: "sensor", PluginID: "gone-plugin",
	})
	plugins := append(testPlugins(), &plugin.Plugin{
		ID: "p-2", PackageName: "doimus-broken", DisplayName: "Broken plugin",
		Status: "error", ErrorMessage: "crashed on boot",
	})
	report := analyze(devices, plugins, nil, nil)
	if report.Status != "critical" || strings.Join(codes(report), ",") != "plugin_error,orphaned_device" {
		t.Fatalf("report = %+v", report)
	}
	if !strings.Contains(report.Issues[0].Message, "crashed on boot") ||
		!strings.Contains(report.Issues[1].Message, "Leftover sensor") {
		t.Fatalf("messages = %+v", report.Issues)
	}
}

func TestHubOwnedDeviceIsIgnored(t *testing.T) {
	report := analyze(testDevices(), testPlugins(), nil, nil)
	if len(report.Issues) != 0 {
		t.Fatalf("issues = %+v, want none (empty plugin_id is hub-owned)", report.Issues)
	}
}

func TestEmptyInputIsHealthy(t *testing.T) {
	report := Analyze(Input{})
	if report.Status != "healthy" || report.Issues == nil || len(report.Issues) != 0 {
		t.Fatalf("report = %+v", report)
	}
}
