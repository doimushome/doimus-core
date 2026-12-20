package diagnostics

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/doimus/backend/internal/plugin"
	"github.com/doimus/backend/internal/registry"
)

const (
	SeverityError   = "error"
	SeverityWarning = "warning"
)

// Issue is one configuration problem found by the checker.
type Issue struct {
	Severity string `json:"severity"`
	Code     string `json:"code"`
	Message  string `json:"message"`
}

// Report is the result of one diagnostics pass.
type Report struct {
	Status             string  `json:"status"` // healthy | warning | critical
	AutomationsChecked int     `json:"automations_checked"`
	DevicesChecked     int     `json:"devices_checked"`
	PluginsChecked     int     `json:"plugins_checked"`
	Issues             []Issue `json:"issues"`
}

// Input is the snapshot the checker audits. Tests build it directly.
type Input struct {
	Devices  []*registry.Device
	Plugins  []*plugin.Plugin
	Rows     []registry.AutomationRow
	RulesErr error
}

// Run audits the hub's live components. Nil components are skipped.
func Run(store *registry.Store, reg *registry.Registry, mgr *plugin.Manager) Report {
	var in Input
	if reg != nil {
		in.Devices = reg.GetAll()
	}
	if mgr != nil {
		in.Plugins = mgr.GetAll()
	}
	if store != nil {
		in.Rows, in.RulesErr = store.GetAllAutomationRows()
	}
	return Analyze(in)
}

// Analyze performs the audit and returns a deterministic report.
func Analyze(in Input) Report {
	report := Report{
		Status:         "healthy",
		DevicesChecked: len(in.Devices),
		PluginsChecked: len(in.Plugins),
		Issues:         []Issue{},
	}
	add := func(severity, code, format string, args ...any) {
		report.Issues = append(report.Issues, Issue{
			Severity: severity,
			Code:     code,
			Message:  fmt.Sprintf(format, args...),
		})
	}
	warn := func(code, format string, args ...any) {
		add(SeverityWarning, code, format, args...)
	}

	deviceByID := make(map[string]*registry.Device, len(in.Devices))
	for _, d := range in.Devices {
		if d != nil {
			deviceByID[d.ID] = d
		}
	}
	pluginIDs := make(map[string]bool, len(in.Plugins))
	for _, p := range in.Plugins {
		if p != nil {
			pluginIDs[p.ID] = true
		}
	}

	if in.RulesErr != nil {
		add(SeverityError, "automations_unreadable", "Automation rules could not be read: %v", in.RulesErr)
	}
	report.AutomationsChecked = len(in.Rows)
	for _, row := range in.Rows {
		checkRule(row, in.Devices, deviceByID, warn, add)
	}

	for _, d := range in.Devices {
		if d == nil || strings.TrimSpace(d.PluginID) == "" || pluginIDs[d.PluginID] {
			continue
		}
		warn("orphaned_device", "Device %q belongs to a plugin that is not installed", deviceLabel(d))
	}

	for _, p := range in.Plugins {
		if p == nil || p.Status != "error" {
			continue
		}
		message := fmt.Sprintf("Plugin %q is in an error state", pluginLabel(p))
		if detail := strings.TrimSpace(p.ErrorMessage); detail != "" {
			message += ": " + detail
		}
		add(SeverityError, "plugin_error", "%s", message)
	}

	slices.SortFunc(report.Issues, func(a, b Issue) int {
		if a.Severity != b.Severity {
			return strings.Compare(a.Severity, b.Severity)
		}
		return strings.Compare(a.Message, b.Message)
	})
	for _, issue := range report.Issues {
		if issue.Severity == SeverityError {
			report.Status = "critical"
			break
		}
		report.Status = "warning"
	}
	return report
}

func checkRule(row registry.AutomationRow, devices []*registry.Device,
	deviceByID map[string]*registry.Device,
	warn func(code, format string, args ...any),
	add func(severity, code, format string, args ...any)) {
	var rule registry.AutomationRule
	if err := json.Unmarshal([]byte(row.Data), &rule); err != nil {
		add(SeverityError, "automation_corrupt", "Automation %q cannot be read and is skipped by the engine",
			ruleLabel(row.Name, row.ID))
		return
	}
	name := ruleLabel(row.Name, row.ID)

	checkWhen := func(w *registry.When, verb string) {
		registry.WalkWhen(w, func(leaf *registry.When) bool {
			if leaf == nil || leaf.Type != "device_state" {
				return false
			}
			if leaf.DeviceID != "" {
				device, ok := deviceByID[leaf.DeviceID]
				if !ok {
					warn("missing_device", "Automation %q %s a device that no longer exists: %q",
						name, verb, leaf.DeviceID)
					return false
				}
				if leaf.Key != "" && !deviceHasKey(device, leaf.Key) {
					warn("unknown_key", "Automation %q %s key %q on %q, but that device does not report it",
						name, verb, leaf.Key, deviceLabel(device))
				}
				return false
			}
			if leaf.DeviceType == "" {
				return false
			}
			matches := devicesOfType(devices, leaf.DeviceType)
			if len(matches) == 0 {
				warn("missing_device_type", "Automation %q %s device type %q, but no device of that type exists",
					name, verb, leaf.DeviceType)
			} else if leaf.Key != "" && !anyDeviceHasKey(matches, leaf.Key) {
				warn("unknown_key", "Automation %q %s key %q on device type %q, but no matching device reports it",
					name, verb, leaf.Key, leaf.DeviceType)
			}
			return false
		})
	}

	checkWhen(&rule.When, "triggers on")
	for i := range rule.Conditions {
		checkWhen(&rule.Conditions[i], "checks")
	}
	for i := range rule.Then {
		checkAction(&rule.Then[i], name, devices, deviceByID, warn)
	}
}

func checkAction(action *registry.ThenAction, name string, devices []*registry.Device,
	deviceByID map[string]*registry.Device, warn func(code, format string, args ...any)) {
	if action == nil || (action.Type != "" && action.Type != "set_device") {
		return
	}
	keys := slices.Sorted(maps.Keys(action.State))

	// The engine resolves a device_type target first and ignores explicit
	// DeviceIDs when both are present, so the checker follows the same order.
	if action.DeviceType != "" {
		matches := devicesOfType(devices, action.DeviceType)
		if len(matches) == 0 {
			warn("missing_device_type", "Automation %q targets device type %q, but no device of that type exists",
				name, action.DeviceType)
			return
		}
		for _, key := range keys {
			if !anyDeviceHasKey(matches, key) {
				warn("unknown_key", "Automation %q sets key %q on device type %q, but no matching device declares it",
					name, key, action.DeviceType)
			}
		}
		return
	}

	for _, id := range action.DeviceIDs {
		device, ok := deviceByID[id]
		if !ok {
			warn("missing_device", "Automation %q targets a device that no longer exists: %q", name, id)
			continue
		}
		for _, key := range keys {
			if !deviceHasKey(device, key) {
				warn("unknown_key", "Automation %q sets key %q on %q, but that device does not declare it",
					name, key, deviceLabel(device))
			}
		}
	}
}

func ruleLabel(name, id string) string {
	if strings.TrimSpace(name) != "" {
		return name
	}
	return id
}

func deviceLabel(d *registry.Device) string {
	if d == nil {
		return ""
	}
	if strings.TrimSpace(d.Name) != "" {
		return d.Name
	}
	return d.ID
}

func pluginLabel(p *plugin.Plugin) string {
	if p == nil {
		return ""
	}
	if strings.TrimSpace(p.DisplayName) != "" {
		return p.DisplayName
	}
	if strings.TrimSpace(p.PackageName) != "" {
		return p.PackageName
	}
	return p.ID
}

func deviceHasKey(d *registry.Device, key string) bool {
	if d == nil || key == "" {
		return false
	}
	if slices.Contains(d.Capabilities, key) {
		return true
	}
	_, ok := d.State[key]
	return ok
}

func devicesOfType(devices []*registry.Device, deviceType string) []*registry.Device {
	var out []*registry.Device
	for _, d := range devices {
		if d != nil && string(d.Type) == deviceType {
			out = append(out, d)
		}
	}
	return out
}

func anyDeviceHasKey(devices []*registry.Device, key string) bool {
	for _, d := range devices {
		if deviceHasKey(d, key) {
			return true
		}
	}
	return false
}
