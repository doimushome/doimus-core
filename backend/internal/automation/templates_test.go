package automation

import "testing"

func TestBuiltInTemplates_ReturnsAllTemplates(t *testing.T) {
	templates := BuiltInTemplates()
	if len(templates) != 18 {
		t.Fatalf("expected 18 built-in templates, got %d", len(templates))
	}
}

func TestBuiltInTemplates_AllHaveRequiredFields(t *testing.T) {
	templates := BuiltInTemplates()
	for _, tmpl := range templates {
		t.Run(tmpl.Name, func(t *testing.T) {
			if tmpl.Name == "" {
				t.Error("template has empty name")
			}
			if !tmpl.Metadata.IsTemplate {
				t.Error("Metadata.IsTemplate is false")
			}
			if tmpl.Metadata.TemplateName == "" {
				t.Error("Metadata.TemplateName is empty")
			}
			if tmpl.Metadata.Version != 3 {
				t.Errorf("Metadata.Version = %d; want 3", tmpl.Metadata.Version)
			}
			if len(tmpl.Then) == 0 {
				t.Error("template has zero actions")
			}

			// Validate When
			switch tmpl.When.Type {
			case "time", "device_state", "sunrise", "sunset":
			default:
				t.Errorf("When.Type = %q; want time, device_state, sunrise or sunset", tmpl.When.Type)
			}

			// Validate each action. The required fields depend on the action type:
			// a set_device writes a state to device targets, while notify/wait/
			// report_state target no device and carry their own payload.
			for i, action := range tmpl.Then {
				switch action.Type {
				case "", "set_device":
					if len(action.State) == 0 {
						t.Errorf("Then[%d] has empty State map", i)
					}
					if len(action.DeviceIDs) == 0 && action.DeviceType == "" {
						t.Errorf("Then[%d] has no DeviceIDs and no DeviceType", i)
					}
					if len(action.DeviceIDs) > 0 && action.DeviceType != "" {
						t.Errorf("Then[%d] has both DeviceIDs and DeviceType set — ambiguous", i)
					}
				case "report_state":
					if action.Report == nil {
						t.Errorf("Then[%d] is a report_state action with no Report payload", i)
					} else if action.Report.Key == "" {
						t.Errorf("Then[%d] report_state action has no key", i)
					}
				case "notify", "wait":
					// Nothing to require here; the engine supplies the content.
				default:
					t.Errorf("Then[%d] has unknown action type %q", i, action.Type)
				}
			}
		})
	}
}

func TestBuiltInTemplates_NoDuplicateNames(t *testing.T) {
	templates := BuiltInTemplates()
	seen := make(map[string]int)
	for _, tmpl := range templates {
		seen[tmpl.Name]++
	}
	for name, count := range seen {
		if count > 1 {
			t.Errorf("duplicate template name %q appears %d times", name, count)
		}
	}
}

func TestBuiltInTemplates_ReturnFreshCopies(t *testing.T) {
	// Verify templates are returned as new pointers each call.
	first := BuiltInTemplates()
	second := BuiltInTemplates()

	if len(first) != len(second) {
		t.Fatal("lengths differ between calls")
	}

	for i := range first {
		if first[i] == second[i] {
			t.Errorf("template %q returned same pointer, expected fresh copy", first[i].Name)
		}
	}
}

func TestBuiltInTemplates_NoPlaceholdersInTimeTriggers(t *testing.T) {
	templates := BuiltInTemplates()
	for _, tmpl := range templates {
		if tmpl.When.Type == "time" {
			if tmpl.When.Time == "" {
				t.Errorf("time-triggered template %q has empty Time field", tmpl.Name)
			}
			if tmpl.When.DeviceID != "" {
				t.Errorf("time-triggered template %q has non-empty DeviceID", tmpl.Name)
			}
		}
	}
}

func TestBuiltInTemplates_DeviceStateTriggersHavePlaceholders(t *testing.T) {
	templates := BuiltInTemplates()
	for _, tmpl := range templates {
		if tmpl.When.Type == "device_state" {
			if tmpl.When.Key == "" {
				t.Errorf("device_state template %q has empty Key", tmpl.Name)
			}
			if tmpl.When.Change == "" {
				t.Errorf("device_state template %q has empty Change", tmpl.Name)
			}
		}
	}
}

func TestBuiltInTemplates_EachTemplateHasUniquePlaceholderReferences(t *testing.T) {
	// Verify that templates use "device_placeholder_N" patterns for device IDs
	// they expect users to replace, and that the same placeholder isn't shared
	// across semantically different devices.
	templates := BuiltInTemplates()
	for _, tmpl := range templates {
		// Collect all device references from When and Then
		deviceRefs := CollectDeviceReferences(tmpl)
		seen := make(map[string]string) // placeholder → which context
		for _, ref := range deviceRefs {
			if ref == "" {
				continue
			}
			if prev, ok := seen[ref]; ok {
				t.Errorf("template %q: device %q used in multiple contexts (%s and %s)", tmpl.Name, ref, prev, ref)
			}
			seen[ref] = ref
		}
	}
}

func TestNightWatchman_Specifics(t *testing.T) {
	tmpl := findTemplate(t, "The Night Watchman")
	if tmpl.When.Type != "time" {
		t.Errorf("When.Type = %q; want 'time'", tmpl.When.Type)
	}
	if tmpl.When.Time != "22:00" {
		t.Errorf("When.Time = %q; want '22:00'", tmpl.When.Time)
	}
	if len(tmpl.Then) != 1 {
		t.Fatalf("expected 1 action, got %d", len(tmpl.Then))
	}
	if tmpl.Then[0].DeviceType != "light" {
		t.Errorf("Then[0].DeviceType = %q; want 'light'", tmpl.Then[0].DeviceType)
	}
	if tmpl.Then[0].State["brightness"] != 20 {
		t.Errorf("brightness = %v; want 20", tmpl.Then[0].State["brightness"])
	}
}

func TestSunsetShade_Specifics(t *testing.T) {
	tmpl := findTemplate(t, "Sunset Shade")
	if tmpl.When.Type != "sunset" {
		t.Errorf("When.Type = %q; want 'sunset'", tmpl.When.Type)
	}
	if len(tmpl.Then) != 2 {
		t.Fatalf("expected 2 actions, got %d", len(tmpl.Then))
	}
	if tmpl.Then[0].MatchDeviceMeta["sun_exposure"] != "west" {
		t.Errorf("Then[0] MatchDeviceMeta[sun_exposure] = %v; want 'west'", tmpl.Then[0].MatchDeviceMeta["sun_exposure"])
	}
	if tmpl.Then[1].MatchDeviceMeta["sun_exposure"] != "south" {
		t.Errorf("Then[1] MatchDeviceMeta[sun_exposure] = %v; want 'south'", tmpl.Then[1].MatchDeviceMeta["sun_exposure"])
	}
}

func TestWaterPlantsWhenDry_Specifics(t *testing.T) {
	tmpl := findTemplate(t, "Water Plants When Dry")
	if tmpl.When.DeviceID != "" {
		t.Errorf("When.DeviceID = %q; want empty (any device with matching meta)", tmpl.When.DeviceID)
	}
	if tmpl.When.DeviceType != "humidity_sensor" {
		t.Errorf("When.DeviceType = %q; want 'humidity_sensor'", tmpl.When.DeviceType)
	}
	if tmpl.When.MatchMeta["zone"] != "plant" {
		t.Errorf("When.MatchMeta[zone] = %v; want 'plant'", tmpl.When.MatchMeta["zone"])
	}
	if tmpl.Then[0].MatchDeviceMeta["zone"] != "plant" {
		t.Errorf("Then[0] MatchDeviceMeta[zone] = %v; want 'plant'", tmpl.Then[0].MatchDeviceMeta["zone"])
	}
}

func findTemplate(t *testing.T, name string) *AutomationRule {
	t.Helper()
	for _, tmpl := range BuiltInTemplates() {
		if tmpl.Name == name {
			return tmpl
		}
	}
	t.Fatalf("template %q not found", name)
	return nil
}

// CollectDeviceReferences is a test helper that returns all device IDs referenced by a rule.
func CollectDeviceReferences(rule *AutomationRule) []string {
	var refs []string
	if rule.When.DeviceID != "" {
		refs = append(refs, rule.When.DeviceID)
	}
	for _, action := range rule.Then {
		refs = append(refs, action.DeviceIDs...)
	}
	return refs
}
