package registry

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

// ─── copyDevice ────────────────────────────────────────────────────────────────

func TestCopyDevice_DeepCopy(t *testing.T) {
	src := &Device{
		ID:           "dev-1",
		Name:         "Original",
		Type:         TypeLight,
		Room:         "Room",
		PluginID:     "plugin",
		State:        map[string]any{"on": true, "brightness": 80},
		Capabilities: []string{"on", "brightness"},
		Metadata:     map[string]any{"model": "X1"},
		Extra:        map[string]any{"tariff": "day"},
		CreatedAt:    time.Now(),
	}

	dst := copyDevice(src)

	// Mutate the original — dst must be unchanged.
	src.State["on"] = false
	src.State["brightness"] = 0
	src.Capabilities[0] = "off"
	src.Metadata["model"] = "X2"
	src.Extra["tariff"] = "night"

	if dst.State["on"] != true {
		t.Error("dst.State[on] was mutated")
	}
	if dst.State["brightness"] != 80 {
		t.Error("dst.State[brightness] was mutated")
	}
	if dst.Capabilities[0] != "on" {
		t.Error("dst.Capabilities was mutated")
	}
	if dst.Metadata["model"] != "X1" {
		t.Error("dst.Metadata was mutated")
	}
	if dst.Extra["tariff"] != "day" {
		t.Error("dst.Extra was mutated")
	}
}

func TestCopyDevice_Nil(t *testing.T) {
	if got := copyDevice(nil); got != nil {
		t.Error("copyDevice(nil) should return nil")
	}
}

func TestCopyDevice_NilSlices(t *testing.T) {
	src := &Device{ID: "dev-2", State: map[string]any{}}
	dst := copyDevice(src)
	if dst.Capabilities != nil {
		t.Error("expected nil Capabilities copy")
	}
	if dst.Metadata != nil {
		t.Error("expected nil Metadata copy")
	}
	if dst.Extra != nil {
		t.Error("expected nil Extra copy")
	}
}

// ─── SyncJSON ──────────────────────────────────────────────────────────────────

func TestSyncJSON_AllowsExtra(t *testing.T) {
	d := Device{
		ID:    "dev-sync",
		Name:  "Sync Test",
		State: map[string]any{"on": true},
		Extra: map[string]any{
			"manufacturer": "Doimus",
			"ip_address":   "192.168.1.10",
			"tariff":       "day", // not in allowlist
		},
	}
	m := d.SyncJSON()
	if m["manufacturer"] != "Doimus" {
		t.Errorf("manufacturer = %v; want Doimus", m["manufacturer"])
	}
	if m["ip_address"] != "192.168.1.10" {
		t.Errorf("ip_address = %v", m["ip_address"])
	}
	if _, ok := m["tariff"]; ok {
		t.Error("tariff should not be in SyncJSON (not in allowlist)")
	}
}

func TestSyncJSON_NoExtra(t *testing.T) {
	d := Device{ID: "dev-2", Name: "No Extra", State: map[string]any{}}
	m := d.SyncJSON()
	if m["id"] != "dev-2" {
		t.Errorf("id = %v", m["id"])
	}
	if _, ok := m["manufacturer"]; ok {
		t.Error("manufacturer should not appear when Extra is empty")
	}
}

// ─── MarshalJSON ───────────────────────────────────────────────────────────────

func TestMarshalJSON_IncludesAllExtra(t *testing.T) {
	d := Device{
		ID:    "dev-marshal",
		Name:  "Marshal",
		State: map[string]any{"on": true},
		Extra: map[string]any{
			"tariff": "day",
			"model":  "Pro",
		},
	}
	b, err := d.MarshalJSON()
	if err != nil {
		t.Fatalf("MarshalJSON: %v", err)
	}
	var result map[string]any
	if err := json.Unmarshal(b, &result); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if result["tariff"] != "day" {
		t.Errorf("tariff = %v; want day", result["tariff"])
	}
	if result["model"] != "Pro" {
		t.Errorf("model = %v; want Pro", result["model"])
	}
}

// ─── UnmarshalJSON ─────────────────────────────────────────────────────────────

func TestUnmarshalJSON_PreservesExtra(t *testing.T) {
	raw := `{
		"id":"dev-unmarshal","name":"Unmarshal","type":"light",
		"room":"Kitchen","plugin_id":"plug","state":{"on":true},
		"capabilities":["on"],"tariff":"day","consumptions":[1.2,3.4]
	}`
	var d Device
	if err := json.Unmarshal([]byte(raw), &d); err != nil {
		t.Fatalf("UnmarshalJSON: %v", err)
	}
	if d.ID != "dev-unmarshal" {
		t.Errorf("ID = %q", d.ID)
	}
	if d.Type != TypeLight {
		t.Errorf("Type = %q", d.Type)
	}
	if d.Extra["tariff"] != "day" {
		t.Errorf("Extra[tariff] = %v", d.Extra["tariff"])
	}
	if _, ok := d.Extra["consumptions"].([]any); !ok {
		t.Errorf("Extra[consumptions] type = %T", d.Extra["consumptions"])
	}
}

// ─── buildTimelineEntry ───────────────────────────────────────────────────────

func TestBuildTimelineEntry_BoolChange(t *testing.T) {
	now := time.Now()
	entry, ok := buildTimelineEntry("dev-1", "on", false, true, now)
	if !ok {
		t.Fatal("expected timeline entry for bool change")
	}
	if entry.EventType != TimelineEventBoolChanged {
		t.Errorf("EventType = %v; want %v", entry.EventType, TimelineEventBoolChanged)
	}
	if entry.OldValue != "false" || entry.NewValue != "true" {
		t.Errorf("values: %s → %s", entry.OldValue, entry.NewValue)
	}
}

func TestBuildTimelineEntry_BoolNoChange(t *testing.T) {
	_, ok := buildTimelineEntry("dev-1", "on", true, true, time.Now())
	if ok {
		t.Error("expected no entry when bool unchanged")
	}
}

func TestBuildTimelineEntry_BatteryLow(t *testing.T) {
	now := time.Now()
	entry, ok := buildTimelineEntry("dev-1", "battery_low", false, true, now)
	if !ok {
		t.Fatal("expected entry for battery_low change")
	}
	if entry.EventType != TimelineEventBatteryLow {
		t.Errorf("EventType = %v; want %v", entry.EventType, TimelineEventBatteryLow)
	}
}

func TestBuildTimelineEntry_BatteryLowNilOld(t *testing.T) {
	// When a plugin starts, oldVal for battery_low is nil — should NOT create entry.
	_, ok := buildTimelineEntry("dev-1", "battery_low", nil, true, time.Now())
	if ok {
		t.Error("expected no entry when oldVal is nil for battery_low")
	}
}

func TestBuildTimelineEntry_OnlineSkipped(t *testing.T) {
	// online state changes should never create timeline entries — they are noise.
	_, ok := buildTimelineEntry("dev-1", "online", false, true, time.Now())
	if ok {
		t.Error("expected no entry for online change")
	}
	_, ok = buildTimelineEntry("dev-1", "online", true, false, time.Now())
	if ok {
		t.Error("expected no entry for online change")
	}
}

func TestBuildTimelineEntry_NilToTrue(t *testing.T) {
	// When a boolean key first appears in state (nil -> true), treat old as false
	// to capture first-ever motion, doorbell, contact events.
	now := time.Now()
	entry, ok := buildTimelineEntry("dev-1", "motion", nil, true, now)
	if !ok {
		t.Fatal("expected entry for nil->true transition")
	}
	if entry.EventType != TimelineEventBoolChanged {
		t.Errorf("EventType = %v; want %v", entry.EventType, TimelineEventBoolChanged)
	}
	if entry.OldValue != "false" || entry.NewValue != "true" {
		t.Errorf("values: %s -> %s; want false -> true", entry.OldValue, entry.NewValue)
	}
}

func TestBuildTimelineEntry_NilToFalse(t *testing.T) {
	// nil -> false: no meaningful event (implicit default unchanged).
	_, ok := buildTimelineEntry("dev-1", "motion", nil, false, time.Now())
	if ok {
		t.Error("expected no entry for nil->false transition")
	}
}

func TestBuildTimelineEntry_MotionTrueRecorded(t *testing.T) {
	now := time.Now()
	entry, ok := buildTimelineEntry("dev-1", "motion", false, true, now)
	if !ok {
		t.Fatal("expected entry for motion false->true")
	}
	if entry.EventType != TimelineEventBoolChanged {
		t.Errorf("EventType = %v; want %v", entry.EventType, TimelineEventBoolChanged)
	}
	if entry.OldValue != "false" || entry.NewValue != "true" {
		t.Errorf("values: %s -> %s; want false -> true", entry.OldValue, entry.NewValue)
	}
}

func TestBuildTimelineEntry_MotionFalseSkipped(t *testing.T) {
	_, ok := buildTimelineEntry("dev-1", "motion", true, false, time.Now())
	if ok {
		t.Error("expected no entry for motion true->false")
	}
}

func TestBuildTimelineEntry_Temperature(t *testing.T) {
	now := time.Now()
	// Delta of 2° >= 1.5° threshold → entry.
	entry, ok := buildTimelineEntry("dev-1", "temperature", 20.0, 22.0, now)
	if !ok {
		t.Fatal("expected entry for temperature change >1.5°")
	}
	if entry.EventType != TimelineEventMajorTempChange {
		t.Errorf("EventType = %v; want %v", entry.EventType, TimelineEventMajorTempChange)
	}
	if entry.Delta == nil || *entry.Delta != 2.0 {
		t.Errorf("Delta = %v; want 2.0", entry.Delta)
	}
}

func TestBuildTimelineEntry_TemperatureSmallDelta(t *testing.T) {
	_, ok := buildTimelineEntry("dev-1", "temperature", 20.0, 20.5, time.Now())
	if ok {
		t.Error("expected no entry for temperature change <1.5°")
	}
}

func TestBuildTimelineEntry_Humidity(t *testing.T) {
	now := time.Now()
	entry, ok := buildTimelineEntry("dev-1", "humidity", 40.0, 50.0, now)
	if !ok {
		t.Fatal("expected entry for humidity change >3%")
	}
	if entry.EventType != TimelineEventMajorHumidityChange {
		t.Errorf("EventType = %v; want %v", entry.EventType, TimelineEventMajorHumidityChange)
	}
}

func TestBuildTimelineEntry_HumiditySmallDelta(t *testing.T) {
	_, ok := buildTimelineEntry("dev-1", "humidity", 40.0, 41.0, time.Now())
	if ok {
		t.Error("expected no entry for humidity change <3%")
	}
}

func TestBuildTimelineEntry_TargetTemp(t *testing.T) {
	now := time.Now()
	entry, ok := buildTimelineEntry("dev-1", "target_temp", 18.0, 21.0, now)
	if !ok {
		t.Fatal("expected entry for target_temp change")
	}
	if entry.EventType != TimelineEventTargetTempChanged {
		t.Errorf("EventType = %v; want %v", entry.EventType, TimelineEventTargetTempChanged)
	}
}

func TestUpdateStateWithSource_PluginSwitchingHeatingLogsPower(t *testing.T) {
	reg := newTestRegistry(t)
	// A heat-only TRV: heating_state is declared, and there is deliberately no
	// min_target_temp, on or power key — none of those are required for the
	// synthetic power event.
	d := &Device{
		ID:           "trv-1",
		Name:         "Radiator TRV",
		Type:         TypeThermostat,
		State:        map[string]any{"temperature": 19.5, "target_temp": 19.5, "heating_state": 1.0},
		Capabilities: []string{"temperature", "target_temp", "heating_state"},
		CreatedAt:    time.Now().Add(-15 * time.Second),
	}
	if err := reg.Save(d); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.UpdateStateWithSource("trv-1", map[string]any{"heating_state": 0.0}, "processor"); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.UpdateStateWithSource("trv-1", map[string]any{"heating_state": 1.0}, "processor"); err != nil {
		t.Fatal(err)
	}
	entries, err := reg.GetTimeline("trv-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("len(entries) = %d; want 2", len(entries))
	}
	want := []struct {
		old, new string
	}{{old: "true", new: "false"}, {old: "false", new: "true"}}
	for i, expected := range want {
		entry := entries[i]
		if entry.StateKey != "on" || entry.EventType != TimelineEventBoolChanged {
			t.Errorf("entry %d: key=%q type=%q; want on/bool_changed", i, entry.StateKey, entry.EventType)
		}
		if entry.OldValue != expected.old || entry.NewValue != expected.new {
			t.Errorf("entry %d: %s → %s; want %s → %s", i, entry.OldValue, entry.NewValue, expected.old, expected.new)
		}
		if entry.SourcePluginID != "processor" {
			t.Errorf("entry %d: SourcePluginID = %q; want processor", i, entry.SourcePluginID)
		}
	}

	// Attribution must survive persistence and be queryable from the plugin's
	// own activity feed, not just from the device timeline.
	pluginEntries, err := reg.GetPluginTimeline("processor")
	if err != nil {
		t.Fatal(err)
	}
	if len(pluginEntries) != 2 {
		t.Fatalf("len(pluginEntries) = %d; want 2", len(pluginEntries))
	}
	for i, expected := range want {
		entry := pluginEntries[i]
		if entry.DeviceID != "trv-1" || entry.DeviceName != "Radiator TRV" {
			t.Errorf("plugin entry %d: device=%q name=%q; want trv-1/Radiator TRV", i, entry.DeviceID, entry.DeviceName)
		}
		if entry.StateKey != "on" || entry.EventType != TimelineEventBoolChanged {
			t.Errorf("plugin entry %d: key=%q type=%q; want on/bool_changed", i, entry.StateKey, entry.EventType)
		}
		if entry.OldValue != expected.old || entry.NewValue != expected.new {
			t.Errorf("plugin entry %d: %s → %s; want %s → %s", i, entry.OldValue, entry.NewValue, expected.old, expected.new)
		}
		if entry.SourcePluginID != "processor" {
			t.Errorf("plugin entry %d: SourcePluginID = %q; want processor", i, entry.SourcePluginID)
		}
	}
}

func TestHeatingStateValue(t *testing.T) {
	tests := []struct {
		name string
		v    any
		want int
		ok   bool
	}{
		{name: "int zero", v: 0, want: 0, ok: true},
		{name: "float heating", v: 1.0, want: 1, ok: true},
		{name: "float cooling", v: 2.0, want: 2, ok: true},
		{name: "json number", v: json.Number("1"), want: 1, ok: true},
		{name: "numeric string", v: "0", want: 0, ok: true},
		{name: "numeric string cooling", v: "2", want: 2, ok: true},
		{name: "bool false", v: false, want: 0, ok: true},
		{name: "bool true", v: true, want: 1, ok: true},
		{name: "bool string false", v: "false", want: 0, ok: true},
		{name: "bool string true", v: "true", want: 1, ok: true},
		{name: "unknown code", v: 3, ok: false},
		{name: "negative", v: -1, ok: false},
		{name: "fractional", v: 0.5, ok: false},
		{name: "non numeric string", v: "heating", ok: false},
		{name: "empty string", v: "", ok: false},
		{name: "nil", v: nil, ok: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := heatingStateValue(tc.v)
			if got != tc.want || ok != tc.ok {
				t.Errorf("heatingStateValue(%v) = (%d, %v); want (%d, %v)", tc.v, got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestUpdateStateWithSource_HeatingStateTriState(t *testing.T) {
	tests := []struct {
		name         string
		old, new     any
		wantPower    bool
		wantOldValue string
		wantNewValue string
	}{
		{name: "off to heating numeric", old: 0.0, new: 1.0, wantPower: true, wantOldValue: "false", wantNewValue: "true"},
		{name: "heating to off numeric", old: 1.0, new: 0.0, wantPower: true, wantOldValue: "true", wantNewValue: "false"},
		{name: "off to heating numeric strings", old: "0", new: "1.0", wantPower: true, wantOldValue: "false", wantNewValue: "true"},
		{name: "heating to off numeric strings", old: "1", new: "0", wantPower: true, wantOldValue: "true", wantNewValue: "false"},
		{name: "off to heating bools", old: false, new: true, wantPower: true, wantOldValue: "false", wantNewValue: "true"},
		{name: "heating to off bool strings", old: "true", new: "false", wantPower: true, wantOldValue: "true", wantNewValue: "false"},
		// 2=cooling is a distinct mode, not "on". None of these are power events.
		{name: "heating to cooling", old: 1.0, new: 2.0},
		{name: "cooling to off", old: 2.0, new: 0.0},
		{name: "off to cooling", old: 0.0, new: 2.0},
		{name: "cooling to heating", old: 2.0, new: 1.0},
		{name: "unknown code", old: 1.0, new: 3.0},
		{name: "negative", old: -1.0, new: 0.0},
		{name: "non numeric junk", old: "heating", new: 0.0},
		{name: "fractional", old: 0.5, new: 1.0},
		{name: "nil to heating", old: nil, new: 1.0},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			reg := newTestRegistry(t)
			d := &Device{
				ID:           "trv-tri",
				Type:         TypeThermostat,
				State:        map[string]any{"heating_state": tc.old},
				Capabilities: []string{"heating_state"},
				CreatedAt:    time.Now().Add(-15 * time.Second),
			}
			if err := reg.Save(d); err != nil {
				t.Fatal(err)
			}
			if _, err := reg.UpdateStateWithSource(d.ID, map[string]any{"heating_state": tc.new}, "processor"); err != nil {
				t.Fatal(err)
			}
			entries, err := reg.GetTimeline(d.ID)
			if err != nil {
				t.Fatal(err)
			}

			var powerEntries, otherEntries []DeviceTimelineEntry
			for _, entry := range entries {
				if entry.StateKey == "on" && entry.EventType == TimelineEventBoolChanged {
					powerEntries = append(powerEntries, entry)
				} else {
					otherEntries = append(otherEntries, entry)
				}
			}
			if !tc.wantPower {
				if len(powerEntries) != 0 {
					t.Fatalf("got %d synthetic on entries; want 0 (%+v)", len(powerEntries), powerEntries)
				}
				// Anything recorded must be the ordinary plugin value-change
				// entry for heating_state, never a synthetic power event.
				for _, entry := range otherEntries {
					if entry.StateKey != "heating_state" || entry.EventType != TimelineEventValueChanged {
						t.Errorf("fallthrough entry: key=%q type=%q; want heating_state/value_changed", entry.StateKey, entry.EventType)
					}
				}
			} else {
				if len(powerEntries) != 1 {
					t.Fatalf("got %d synthetic on entries; want 1 (%+v)", len(powerEntries), entries)
				}
				entry := powerEntries[0]
				if entry.OldValue != tc.wantOldValue || entry.NewValue != tc.wantNewValue {
					t.Errorf("values: %s → %s; want %s → %s", entry.OldValue, entry.NewValue, tc.wantOldValue, tc.wantNewValue)
				}
				if entry.SourcePluginID != "processor" {
					t.Errorf("SourcePluginID = %q; want processor", entry.SourcePluginID)
				}
			}

			pluginEntries, err := reg.GetPluginTimeline("processor")
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range pluginEntries {
				if entry.StateKey == "on" && entry.EventType == TimelineEventBoolChanged && !tc.wantPower {
					t.Errorf("plugin timeline contains synthetic on entry for %s", tc.name)
				}
			}
			if tc.wantPower && len(pluginEntries) != 1 {
				t.Errorf("plugin timeline entries = %d; want 1", len(pluginEntries))
			}
		})
	}
}

func TestUpdateStateWithSource_HeatingStateShapeGate(t *testing.T) {
	tests := []struct {
		name   string
		source string
		mutate func(*Device)
		write  map[string]any
	}{
		{
			name:   "ordinary write without source",
			source: "",
			write:  map[string]any{"heating_state": 0.0},
		},
		{
			name:   "non thermostat type",
			source: "processor",
			mutate: func(d *Device) { d.Type = TypeAirConditioner },
			write:  map[string]any{"heating_state": 0.0},
		},
		{
			name:   "heating_state capability missing",
			source: "processor",
			mutate: func(d *Device) { d.Capabilities = []string{"temperature"} },
			write:  map[string]any{"heating_state": 0.0},
		},
		{
			name:   "on in state",
			source: "processor",
			mutate: func(d *Device) { d.State["on"] = true },
			write:  map[string]any{"heating_state": 0.0},
		},
		{
			name:   "power in state",
			source: "processor",
			mutate: func(d *Device) { d.State["power"] = 0.0 },
			write:  map[string]any{"heating_state": 0.0},
		},
		{
			name:   "on in capabilities",
			source: "processor",
			mutate: func(d *Device) { d.Capabilities = append(d.Capabilities, "on") },
			write:  map[string]any{"heating_state": 0.0},
		},
		{
			name:   "power in capabilities",
			source: "processor",
			mutate: func(d *Device) { d.Capabilities = append(d.Capabilities, "power") },
			write:  map[string]any{"heating_state": 0.0},
		},
		{
			name:   "min_target_temp is not a TRV marker",
			source: "processor",
			mutate: func(d *Device) {
				d.Type = TypeLight
				d.State["min_target_temp"] = 5.0
				d.Capabilities = []string{"heating_state", "min_target_temp"}
			},
			write: map[string]any{"heating_state": 0.0},
		},
		{
			name:   "on in same write",
			source: "processor",
			write:  map[string]any{"heating_state": 0.0, "on": false},
		},
		{
			name:   "power in same write",
			source: "processor",
			write:  map[string]any{"heating_state": 0.0, "power": 5.0},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			reg := newTestRegistry(t)
			d := &Device{
				ID:           "trv-shape",
				Type:         TypeThermostat,
				State:        map[string]any{"heating_state": 1.0},
				Capabilities: []string{"heating_state"},
				CreatedAt:    time.Now().Add(-15 * time.Second),
			}
			if tc.mutate != nil {
				tc.mutate(d)
			}
			if err := reg.Save(d); err != nil {
				t.Fatal(err)
			}
			if _, err := reg.UpdateStateWithSource(d.ID, tc.write, tc.source); err != nil {
				t.Fatal(err)
			}
			entries, err := reg.GetTimeline(d.ID)
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range entries {
				if entry.StateKey == "on" && entry.EventType == TimelineEventBoolChanged {
					t.Errorf("unexpected synthetic on entry: %+v", entry)
				}
			}
		})
	}
}

func TestUpdateStateWithSource_HeatingStateMultiKeyWriteOrderIndependent(t *testing.T) {
	// Go map iteration order is unspecified: a shape flag must not depend on
	// whether heating_state or on/power is visited first.
	for i := 0; i < 20; i++ {
		reg := newTestRegistry(t)
		d := &Device{
			ID:           "trv-multi",
			Type:         TypeThermostat,
			State:        map[string]any{"heating_state": 1.0},
			Capabilities: []string{"heating_state"},
			CreatedAt:    time.Now().Add(-15 * time.Second),
		}
		if err := reg.Save(d); err != nil {
			t.Fatal(err)
		}
		if _, err := reg.UpdateStateWithSource(d.ID, map[string]any{
			"heating_state": 0.0,
			"on":            false,
			"power":         5.0,
		}, "processor"); err != nil {
			t.Fatal(err)
		}
		entries, err := reg.GetTimeline(d.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if entry.StateKey == "on" && entry.EventType == TimelineEventBoolChanged {
				t.Fatalf("iteration %d: synthetic on entry in multi-key write: %+v", i, entry)
			}
		}
	}
}

func TestUpdateStateWithSource_HeatingStateDuringInitialSync(t *testing.T) {
	reg := newTestRegistry(t)
	d := &Device{
		ID:           "trv-sync",
		Type:         TypeThermostat,
		State:        map[string]any{"heating_state": 1.0, "temperature": 20.0},
		Capabilities: []string{"heating_state", "temperature"},
		CreatedAt:    time.Now(), // inside the 10s sync window
	}
	if err := reg.Save(d); err != nil {
		t.Fatal(err)
	}

	if _, err := reg.UpdateStateWithSource(d.ID, map[string]any{"heating_state": 0.0}, "processor"); err != nil {
		t.Fatal(err)
	}
	entries, err := reg.GetTimeline(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("len(entries) = %d; want 1 during initial sync", len(entries))
	}
	entry := entries[0]
	if entry.StateKey != "on" || entry.EventType != TimelineEventBoolChanged ||
		entry.OldValue != "true" || entry.NewValue != "false" {
		t.Errorf("synthetic entry = %+v; want on/bool_changed true → false", entry)
	}
	if entry.SourcePluginID != "processor" {
		t.Errorf("SourcePluginID = %q; want processor", entry.SourcePluginID)
	}
	pluginEntries, err := reg.GetPluginTimeline("processor")
	if err != nil {
		t.Fatal(err)
	}
	if len(pluginEntries) != 1 || pluginEntries[0].StateKey != "on" || pluginEntries[0].SourcePluginID != "processor" {
		t.Errorf("plugin timeline = %+v; want one attributed on entry", pluginEntries)
	}

	// Generic entries must still be suppressed inside the sync window.
	if _, err := reg.UpdateStateWithSource(d.ID, map[string]any{"temperature": 30.0}, "processor"); err != nil {
		t.Fatal(err)
	}
	entries, err = reg.GetTimeline(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("len(entries) after generic write = %d; want 1 (initial-sync suppression)", len(entries))
	}
}

func TestBuildTimelineEntry_Position(t *testing.T) {
	now := time.Now()
	entry, ok := buildTimelineEntry("dev-1", "position", 50.0, 100.0, now)
	if !ok {
		t.Fatal("expected entry for position change 50→100")
	}
	if entry.EventType != TimelineEventPositionChanged {
		t.Errorf("EventType = %v; want %v", entry.EventType, TimelineEventPositionChanged)
	}
}

func TestBuildTimelineEntry_PowerSpike(t *testing.T) {
	now := time.Now()
	entry, ok := buildTimelineEntry("dev-1", "power", 500.0, 1000.0, now)
	if !ok {
		t.Fatal("expected entry for power jump 500→1000")
	}
	if entry.EventType != TimelineEventPowerSpike {
		t.Errorf("EventType = %v; want %v", entry.EventType, TimelineEventPowerSpike)
	}
	if entry.Delta == nil || *entry.Delta != 500.0 {
		t.Errorf("Delta = %v; want 500.0", entry.Delta)
	}
}

func TestBuildTimelineEntry_PowerSpikeSmallChange(t *testing.T) {
	_, ok := buildTimelineEntry("dev-1", "power", 900.0, 1100.0, time.Now())
	if ok {
		t.Error("expected no entry for small power change 900→1100")
	}
}

func TestBuildTimelineEntry_PowerSpikeLargeAbsolute(t *testing.T) {
	now := time.Now()
	entry, ok := buildTimelineEntry("dev-1", "power", 5000.0, 6200.0, now)
	if !ok {
		t.Fatal("expected entry for large power jump 5000→6200")
	}
	if entry.EventType != TimelineEventPowerSpike {
		t.Errorf("EventType = %v; want %v", entry.EventType, TimelineEventPowerSpike)
	}
}

func TestBuildTimelineEntry_PowerSpikeBelowThreshold(t *testing.T) {
	_, ok := buildTimelineEntry("dev-1", "power", 100.0, 500.0, time.Now())
	if ok {
		t.Error("expected no entry for power jump below 500W threshold")
	}
}

func TestBuildTimelineEntry_ZeroOldNumeric(t *testing.T) {
	// Skip 0→real transitions (first-state debounce per AGENT.md).
	_, ok := buildTimelineEntry("dev-1", "temperature", 0.0, 22.5, time.Now())
	if ok {
		t.Error("expected no entry for 0→real transition (first-state debounce) for temperature")
	}
	_, ok = buildTimelineEntry("dev-1", "position", 0.0, 100.0, time.Now())
	if ok {
		t.Error("expected no entry for 0→real transition (first-state debounce) for position")
	}
}

func TestBuildTimelineEntry_UnknownKey(t *testing.T) {
	_, ok := buildTimelineEntry("dev-1", "unknown_metric", 1.0, 5.0, time.Now())
	if ok {
		t.Error("expected no entry for unknown state key")
	}
}

// ─── buildSpecTimelineEntry / plugin-declared activity ──────────────────────────

func TestParseActivitySpec_ObjectForm(t *testing.T) {
	meta := map[string]any{
		"activity": map[string]any{
			"pm25":  map[string]any{"label": "PM2.5", "threshold": 5.0},
			"aqi":   map[string]any{"label": "AQI"},
			"other": nil,
		},
	}
	spec := ParseActivitySpec(meta)
	if spec == nil {
		t.Fatal("expected non-nil spec")
	}
	if !spec.Declares("pm25") || !spec.Declares("aqi") || !spec.Declares("other") {
		t.Error("expected all keys declared")
	}
	if spec.Declares("missing") {
		t.Error("missing key should not be declared")
	}
	if got := spec.Threshold("pm25"); got != 5.0 {
		t.Errorf("Threshold(pm25) = %v; want 5.0", got)
	}
	if got := spec.Threshold("aqi"); got != 0 {
		t.Errorf("Threshold(aqi) = %v; want 0 (default)", got)
	}
}

func TestParseActivitySpec_ArrayForm(t *testing.T) {
	spec := ParseActivitySpec(map[string]any{
		"activity": []any{"pm25", "occupancy"},
	})
	if spec == nil {
		t.Fatal("expected non-nil spec")
	}
	if !spec.Declares("pm25") || !spec.Declares("occupancy") {
		t.Error("expected array keys declared")
	}
	if got := spec.Threshold("pm25"); got != 0 {
		t.Errorf("Threshold(pm25) = %v; want 0", got)
	}
}

func TestParseActivitySpec_NilForAbsentOrInvalid(t *testing.T) {
	if spec := ParseActivitySpec(nil); spec != nil {
		t.Error("expected nil for empty metadata")
	}
	if spec := ParseActivitySpec(map[string]any{}); spec != nil {
		t.Error("expected nil for empty metadata")
	}
	if spec := ParseActivitySpec(map[string]any{"activity": "pm25"}); spec != nil {
		t.Error("expected nil for non-object/array activity value")
	}
}

func TestBuildSpecTimelineEntry_DeclaredNumeric(t *testing.T) {
	spec := ParseActivitySpec(map[string]any{
		"activity": map[string]any{"pm25": map[string]any{"threshold": 5.0}},
	})
	now := time.Now()
	entry, ok := buildSpecTimelineEntry("dev-1", "pm25", 12.0, 25.0, now, spec)
	if !ok {
		t.Fatal("expected entry for declared numeric change above threshold")
	}
	if entry.EventType != TimelineEventValueChanged {
		t.Errorf("EventType = %v; want %v", entry.EventType, TimelineEventValueChanged)
	}
	if entry.Delta == nil || *entry.Delta != 13.0 {
		t.Errorf("Delta = %v; want 13.0", entry.Delta)
	}
}

func TestBuildSpecTimelineEntry_BelowThreshold(t *testing.T) {
	spec := ParseActivitySpec(map[string]any{
		"activity": map[string]any{"pm25": map[string]any{"threshold": 5.0}},
	})
	_, ok := buildSpecTimelineEntry("dev-1", "pm25", 12.0, 13.0, time.Now(), spec)
	if ok {
		t.Error("expected no entry below declared threshold")
	}
}

func TestBuildSpecTimelineEntry_DefaultThresholdAnyChange(t *testing.T) {
	spec := ParseActivitySpec(map[string]any{"activity": []any{"rssi"}})
	now := time.Now()
	entry, ok := buildSpecTimelineEntry("dev-1", "rssi", -50.0, -48.0, now, spec)
	if !ok {
		t.Fatal("expected entry for any change when threshold defaults to 0")
	}
	if entry.EventType != TimelineEventValueChanged {
		t.Errorf("EventType = %v; want %v", entry.EventType, TimelineEventValueChanged)
	}
}

func TestBuildSpecTimelineEntry_ZeroOldLogged(t *testing.T) {
	// Unlike the built-in numeric keys, the 0→real suppression is not applied
	// to plugin-declared keys: 0 can be a legitimate value (occupancy, presence).
	spec := ParseActivitySpec(map[string]any{"activity": []any{"occupancy"}})
	now := time.Now()
	entry, ok := buildSpecTimelineEntry("dev-1", "occupancy", 0, 1, now, spec)
	if !ok {
		t.Fatal("expected entry for occupancy 0→1 (legitimate binary transition)")
	}
	if entry.OldValue != "0" || entry.NewValue != "1" {
		t.Errorf("values: %s → %s; want 0 → 1", entry.OldValue, entry.NewValue)
	}
}

func TestBuildSpecTimelineEntry_NotDeclaredOrNoSpec(t *testing.T) {
	if _, ok := buildSpecTimelineEntry("dev-1", "pm25", 1.0, 5.0, time.Now(), nil); ok {
		t.Error("expected no entry without a spec")
	}
	spec := ParseActivitySpec(map[string]any{"activity": []any{"aqi"}})
	if _, ok := buildSpecTimelineEntry("dev-1", "pm25", 1.0, 5.0, time.Now(), spec); ok {
		t.Error("expected no entry for undeclared key")
	}
	if _, ok := buildSpecTimelineEntry("dev-1", "aqi", 1, "high", time.Now(), spec); ok {
		t.Error("expected no entry for non-numeric declared key")
	}
}

// ─── UpdateState end-to-end with plugin-declared activity ───────────────────────

func TestUpdateState_PluginDeclaredActivity(t *testing.T) {
	reg := newTestRegistry(t)
	d := &Device{
		ID:        "aq-sensor-1",
		Name:      "Air Sensor",
		State:     map[string]any{"pm25": 12.0},
		CreatedAt: time.Now().Add(-15 * time.Second), // outside initial sync window
		Metadata: map[string]any{
			"activity": map[string]any{"pm25": map[string]any{"threshold": 5.0}},
		},
	}
	if err := reg.Save(d); err != nil {
		t.Fatal(err)
	}

	if _, err := reg.UpdateState("aq-sensor-1", map[string]any{"pm25": 30.0}); err != nil {
		t.Fatal(err)
	}
	entries, err := reg.GetTimeline("aq-sensor-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected 1 timeline entry, got %d", len(entries))
	}
	if entries[0].StateKey != "pm25" {
		t.Errorf("StateKey = %q; want pm25", entries[0].StateKey)
	}
	if entries[0].EventType != TimelineEventValueChanged {
		t.Errorf("EventType = %v; want %v", entries[0].EventType, TimelineEventValueChanged)
	}
}

func TestUpdateState_PluginDeclaredActivityWithoutSpec(t *testing.T) {
	reg := newTestRegistry(t)
	d := &Device{
		ID:        "aq-sensor-2",
		Name:      "Air Sensor",
		State:     map[string]any{"pm25": 12.0},
		CreatedAt: time.Now().Add(-15 * time.Second),
	}
	if err := reg.Save(d); err != nil {
		t.Fatal(err)
	}

	// Without metadata.activity, pm25 must NOT produce a timeline entry.
	if _, err := reg.UpdateState("aq-sensor-2", map[string]any{"pm25": 30.0}); err != nil {
		t.Fatal(err)
	}
	entries, err := reg.GetTimeline("aq-sensor-2")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected 0 timeline entries, got %d", len(entries))
	}
}

func TestBuildTimelineEntry_MixedTypes(t *testing.T) {
	// Bool → numeric should produce no entry.
	_, ok := buildTimelineEntry("dev-1", "on", "hello", true, time.Now())
	if ok {
		t.Error("expected no entry for string→bool transition")
	}
}

func TestBuildTimelineEntry_IntToFloat(t *testing.T) {
	now := time.Now()
	entry, ok := buildTimelineEntry("dev-1", "position", 50, 100.0, now)
	if !ok {
		t.Fatal("expected entry for int→float position change")
	}
	if entry.EventType != TimelineEventPositionChanged {
		t.Errorf("EventType = %v; want %v", entry.EventType, TimelineEventPositionChanged)
	}
}

// ─── UpdateState with _remove_state ──────────────────────────────────────────────

func TestUpdateState_RemoveStateKeys(t *testing.T) {
	reg := newTestRegistry(t)
	d := &Device{
		ID:        "cam-2",
		Name:      "Camera",
		State:     map[string]any{"battery": 0, "night_vision": true, "online": true},
		CreatedAt: time.Now().Add(-15 * time.Second), // outside initial sync window
	}
	if err := reg.Save(d); err != nil {
		t.Fatal(err)
	}

	_, err := reg.UpdateState("cam-2", map[string]any{
		"battery":       20,
		"_remove_state": []any{"night_vision", "sd_status"},
	})
	if err != nil {
		t.Fatal(err)
	}

	saved, _ := reg.GetByID("cam-2")
	if _, exists := saved.State["night_vision"]; exists {
		t.Error("night_vision should have been removed")
	}
	if _, exists := saved.State["_remove_state"]; exists {
		t.Error("_remove_state must not be persisted in device state")
	}
	if saved.State["battery"] != 20 {
		t.Errorf("battery = %v; want 20", saved.State["battery"])
	}
	if _, exists := saved.State["online"]; !exists {
		t.Error("keys not named in _remove_state must survive")
	}
}

// ─── newTestRegistry ─────────────────────────────────────────────────────────────

// newTestRegistry builds an in-memory registry (SQLite ":memory:").
func newTestRegistry(t *testing.T) *Registry {
	t.Helper()
	store, err := NewStore(":memory:", "")
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	reg, err := NewRegistry(store)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	return reg
}

// ─── UpdateState with _capture_id ────────────────────────────────────────────────

func TestUpdateState_WithCaptureID(t *testing.T) {
	reg := newTestRegistry(t)
	d := &Device{
		ID:        "cam-1",
		Name:      "Camera",
		State:     map[string]any{"motion": false, "online": true},
		CreatedAt: time.Now().Add(-15 * time.Second), // outside initial sync window
	}
	if err := reg.Save(d); err != nil {
		t.Fatal(err)
	}

	_, err := reg.UpdateState("cam-1", map[string]any{
		"motion":      true,
		"_capture_id": "motion_1234567890",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Verify _capture_id is NOT stored in device state
	saved, _ := reg.GetByID("cam-1")
	if _, exists := saved.State["_capture_id"]; exists {
		t.Error("_capture_id should not be persisted in device state")
	}

	// Verify timeline entry has the correct image_key
	entries, err := reg.GetTimeline("cam-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected 1 timeline entry, got %d", len(entries))
	}
	if entries[0].ImageKey != "motion_1234567890" {
		t.Errorf("ImageKey = %q; want %q", entries[0].ImageKey, "motion_1234567890")
	}
}

// ─── recordSample (temperature/humidity ≤ 0) ─────────────────────────────────

func TestRecordSample_SkipsNonPositiveTemperature(t *testing.T) {
	reg := newTestRegistry(t)
	d := &Device{
		ID:        "thermo-1",
		Name:      "Thermo",
		State:     map[string]any{"temperature": 0.0},
		CreatedAt: time.Now().Add(-15 * time.Second),
	}
	if err := reg.Save(d); err != nil {
		t.Fatal(err)
	}

	// A 0° registration default must not produce a sample (avoids a 0° sparkline).
	samples, err := reg.GetSamples("thermo-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(samples) != 0 {
		t.Fatalf("expected 0 samples for temperature 0, got %d", len(samples))
	}

	// A real reading gets recorded.
	if _, err := reg.UpdateState("thermo-1", map[string]any{"temperature": 24.5}); err != nil {
		t.Fatal(err)
	}
	samples, err = reg.GetSamples("thermo-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(samples) != 1 {
		t.Fatalf("expected 1 sample for real temperature, got %d", len(samples))
	}
	if samples[0].Temperature == nil || *samples[0].Temperature != 24.5 {
		t.Errorf("Temperature = %v; want 24.5", samples[0].Temperature)
	}
}

func TestRecordSample_SkipsNonPositiveHumidity(t *testing.T) {
	reg := newTestRegistry(t)
	d := &Device{
		ID:        "sensor-1",
		Name:      "Sensor",
		State:     map[string]any{"humidity": -1.0},
		CreatedAt: time.Now().Add(-15 * time.Second),
	}
	if err := reg.Save(d); err != nil {
		t.Fatal(err)
	}
	samples, err := reg.GetSamples("sensor-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(samples) != 0 {
		t.Fatalf("expected 0 samples for negative humidity, got %d", len(samples))
	}
}

// ─── computeDelta ──────────────────────────────────────────────────────────────

func TestComputeDelta(t *testing.T) {
	d := computeDelta("10", "20")
	if d == nil || *d != 10 {
		t.Errorf("computeDelta = %v; want 10", d)
	}
}

func TestComputeDelta_Invalid(t *testing.T) {
	if d := computeDelta("abc", "20"); d != nil {
		t.Errorf("expected nil for invalid old value, got %v", d)
	}
	if d := computeDelta("10", "xyz"); d != nil {
		t.Errorf("expected nil for invalid new value, got %v", d)
	}
}

// ─── OnDeviceRemoved ───────────────────────────────────────────────────────────

// A deletion must notify subscribers so they can drop per-device state of their
// own. The push relay's change detector relies on this: keeping a removed
// device's baseline silently suppressed an alert when it was re-added active.
func TestDeleteFiresOnDeviceRemoved(t *testing.T) {
	reg := newTestRegistry(t)
	if err := reg.Save(&Device{ID: "dev-1", Name: "Lamp", Type: TypeLight}); err != nil {
		t.Fatalf("Save: %v", err)
	}

	var removed []string
	reg.SetOnDeviceRemoved(func(id string) { removed = append(removed, id) })

	if err := reg.Delete("dev-1"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if len(removed) != 1 || removed[0] != "dev-1" {
		t.Fatalf("OnDeviceRemoved calls = %v; want [dev-1]", removed)
	}

	// A delete that matches nothing must not fire the hook.
	if err := reg.Delete("dev-1"); err == nil {
		t.Fatal("Delete of a missing device = nil; want error")
	}
	if len(removed) != 1 {
		t.Fatalf("OnDeviceRemoved fired for a missing device: %v", removed)
	}
}

// ─── OnDeviceAdded ───────────────────────────────────────────────────────

// A first registration must notify subscribers so connected clients can
// learn about devices hub subsystems add at runtime (e.g. the weather
// sensor). Re-saving an existing device must not fire the hook.
func TestSaveFiresOnDeviceAdded(t *testing.T) {
	reg := newTestRegistry(t)

	var added []string
	reg.SetOnDeviceAdded(func(d *Device) { added = append(added, d.ID) })

	if err := reg.Save(&Device{ID: "dev-1", Name: "Lamp", Type: TypeLight}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	// Upserting the same device again is not an addition.
	if err := reg.Save(&Device{ID: "dev-1", Name: "Lamp 2", Type: TypeLight}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if len(added) != 1 || added[0] != "dev-1" {
		t.Fatalf("OnDeviceAdded calls = %v; want [dev-1]", added)
	}

	// Devices loaded from the store at startup are not additions either.
	store, err := NewStore(":memory:", "")
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	if err := store.SaveDevice(&Device{ID: "dev-2", Name: "Persisted"}); err != nil {
		t.Fatalf("SaveDevice: %v", err)
	}
	reg2, err := NewRegistry(store)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	reg2.SetOnDeviceAdded(func(d *Device) { added = append(added, d.ID) })
	if err := reg2.Save(&Device{ID: "dev-2", Name: "Persisted"}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if len(added) != 1 {
		t.Fatalf("OnDeviceAdded fired for a pre-existing device: %v", added)
	}
}

func TestAllDeviceTypesAreUniqueAndDocumented(t *testing.T) {
	doc, err := os.ReadFile("../../../PLUGIN.md")
	if err != nil {
		t.Fatalf("read PLUGIN.md: %v", err)
	}
	seen := make(map[DeviceType]bool, len(AllDeviceTypes))
	for _, typ := range AllDeviceTypes {
		if seen[typ] {
			t.Errorf("duplicate device type %q in AllDeviceTypes", typ)
		}
		seen[typ] = true
		if !strings.Contains(string(doc), "| `"+string(typ)+"` |") {
			t.Errorf("device type %q is missing from the PLUGIN.md type table", typ)
		}
	}
}
