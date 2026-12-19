package presence

import (
"log/slog"
	"slices"
	"testing"

	"github.com/doimus/backend/internal/registry"
)

func newTestAggregator(t *testing.T) (*Aggregator, *registry.Registry) {
	t.Helper()
	store, err := registry.NewStore(":memory:", "test-secret")
	if err != nil {
		t.Fatalf("registry.NewStore: %v", err)
	}
	reg, err := registry.NewRegistry(store)
	if err != nil {
		t.Fatalf("registry.NewRegistry: %v", err)
	}
	return New(reg, slog.New(slog.DiscardHandler), nil), reg
}

func saveDevice(t *testing.T, reg *registry.Registry, d *registry.Device) {
	t.Helper()
	if err := reg.Save(d); err != nil {
		t.Fatalf("reg.Save(%s): %v", d.ID, err)
	}
}

func TestRecompute_CountsOccupiedDevices(t *testing.T) {
	agg, reg := newTestAggregator(t)
	agg.ensureDevice()

	// Two people home, reported in the two shapes plugins send.
	saveDevice(t, reg, &registry.Device{
		ID: "person-1", Name: "Matteo", Type: registry.TypeSensor,
		Capabilities: []string{"occupancy", "rssi"},
		State:        map[string]any{"occupancy": float64(1), "rssi": float64(-55)},
	})
	saveDevice(t, reg, &registry.Device{
		ID: "person-2", Name: "Sara", Type: registry.TypeSensor,
		Capabilities: []string{"occupancy", "rssi"},
		State:        map[string]any{"occupancy": true, "rssi": float64(-60)},
	})
	// Away person and a non-occupancy device must not count.
	saveDevice(t, reg, &registry.Device{
		ID: "person-3", Name: "Away", Type: registry.TypeSensor,
		Capabilities: []string{"occupancy", "rssi"},
		State:        map[string]any{"occupancy": float64(0), "rssi": float64(-95)},
	})
	saveDevice(t, reg, &registry.Device{
		ID: "motion-1", Name: "Hall PIR", Type: registry.TypeSensor,
		Capabilities: []string{"motion"},
		State:        map[string]any{"motion": true},
	})
	// A PIR that reports occupancy without the presence_feeder marker (or a
	// legacy feeder signal) is a generic occupancy sensor, not a person.
	saveDevice(t, reg, &registry.Device{
		ID: "pir-occupancy", Name: "Hall Occupancy PIR", Type: registry.TypeSensor,
		Capabilities: []string{"occupancy"},
		State:        map[string]any{"occupancy": true},
	})

	agg.Recompute()

	d, err := reg.GetByID(DeviceID)
	if err != nil {
		t.Fatalf("GetByID(%s): %v", DeviceID, err)
	}
	if got := d.State[StateKey]; got != 2 {
		t.Errorf("people_home = %v; want 2", got)
	}
}

func TestRecompute_DedupsPersonAcrossFeeders(t *testing.T) {
	agg, reg := newTestAggregator(t)
	agg.ensureDevice()

	// The same person seen by two feeders (BLE + LAN) counts once, and is
	// home when either feeder says so.
	saveDevice(t, reg, &registry.Device{
		ID: "ble-matteo", Name: "Matteo", Type: registry.TypeSensor,
		Capabilities: []string{"occupancy", "rssi"},
		Metadata:     map[string]any{"person_id": "matteo"},
		State:        map[string]any{"occupancy": float64(0)},
	})
	saveDevice(t, reg, &registry.Device{
		ID: "lan-matteo", Name: "Matteo", Type: registry.TypeSensor,
		Capabilities: []string{"occupancy"},
		Metadata:     map[string]any{"person_id": "matteo"},
		State:        map[string]any{"occupancy": float64(1)},
	})
	saveDevice(t, reg, &registry.Device{
		ID: "lan-sara", Name: "Sara", Type: registry.TypeSensor,
		Capabilities: []string{"occupancy"},
		Metadata:     map[string]any{"person_id": "sara"},
		State:        map[string]any{"occupancy": float64(0)},
	})

	agg.Recompute()
	if d, _ := reg.GetByID(DeviceID); d.State[StateKey] != 1 {
		t.Errorf("people_home = %v; want 1 (Matteo via either feeder, Sara away)", d.State[StateKey])
	}

	// Both feeders home still counts Matteo once.
	if _, err := reg.UpdateState("ble-matteo", map[string]any{"occupancy": float64(1)}); err != nil {
		t.Fatalf("UpdateState: %v", err)
	}
	agg.Recompute()
	if d, _ := reg.GetByID(DeviceID); d.State[StateKey] != 1 {
		t.Errorf("people_home = %v; want 1 with both feeders home", d.State[StateKey])
	}

	// One feeder dropping must not flip him away while the other still sees him.
	if _, err := reg.UpdateState("lan-matteo", map[string]any{"occupancy": float64(0)}); err != nil {
		t.Fatalf("UpdateState: %v", err)
	}
	agg.Recompute()
	if d, _ := reg.GetByID(DeviceID); d.State[StateKey] != 1 {
		t.Errorf("people_home = %v; want 1 while BLE still sees him", d.State[StateKey])
	}
}

func TestRecompute_NoWriteWhenUnchanged(t *testing.T) {
	agg, reg := newTestAggregator(t)
	agg.ensureDevice()
	saveDevice(t, reg, &registry.Device{
		ID: "person-1", Name: "Matteo", Type: registry.TypeSensor,
		Capabilities: []string{"occupancy", "rssi"},
		State:        map[string]any{"occupancy": float64(1)},
	})
	agg.Recompute()

	var fired []string
	reg.SetOnStateChange(func(deviceID string, state map[string]any) {
		fired = append(fired, deviceID)
	})

	// A state change that does not alter the count (a better RSSI
	// reading from an already-home person) must not re-write the
	// aggregate.
	if _, err := reg.UpdateState("person-1", map[string]any{"rssi": float64(-50)}); err != nil {
		t.Fatalf("UpdateState: %v", err)
	}
	agg.Recompute()

	for _, id := range fired {
		if id == DeviceID {
			t.Error("people-at-home re-written although the count did not change")
		}
	}
}

func TestRecompute_TracksOccupancyFlips(t *testing.T) {
	agg, reg := newTestAggregator(t)
	agg.ensureDevice()
	saveDevice(t, reg, &registry.Device{
		ID: "person-1", Name: "Matteo", Type: registry.TypeSensor,
		Capabilities: []string{"occupancy", "presence_feeder"},
		State:        map[string]any{"occupancy": float64(0)},
	})
	agg.Recompute()

	if _, err := reg.UpdateState("person-1", map[string]any{"occupancy": float64(1)}); err != nil {
		t.Fatalf("UpdateState: %v", err)
	}
	agg.Recompute()
	if d, _ := reg.GetByID(DeviceID); d.State[StateKey] != 1 {
		t.Errorf("people_home = %v; want 1 after arrival", d.State[StateKey])
	}

	if _, err := reg.UpdateState("person-1", map[string]any{"occupancy": float64(0)}); err != nil {
		t.Fatalf("UpdateState: %v", err)
	}
	agg.Recompute()
	if d, _ := reg.GetByID(DeviceID); d.State[StateKey] != 0 {
		t.Errorf("people_home = %v; want 0 after departure", d.State[StateKey])
	}
}

func TestRecompute_BroadcastsOnRealChanges(t *testing.T) {
	store, err := registry.NewStore(":memory:", "test-secret")
	if err != nil {
		t.Fatalf("registry.NewStore: %v", err)
	}
	reg, err := registry.NewRegistry(store)
	if err != nil {
		t.Fatalf("registry.NewRegistry: %v", err)
	}
	var events []string
	agg := New(reg, slog.New(slog.DiscardHandler), func(event string, data any) {
		events = append(events, event)
	})
	agg.ensureDevice()
	saveDevice(t, reg, &registry.Device{
		ID: "person-1", Name: "Matteo", Type: registry.TypeSensor,
		Capabilities: []string{"occupancy", "presence_feeder"},
		State:        map[string]any{"occupancy": float64(0)},
	})
	agg.Recompute()
	before := len(events)

	// An unchanged count must not broadcast: the app would redraw for nothing.
	agg.Recompute()
	if len(events) != before {
		t.Fatalf("unchanged count broadcast %d event(s)", len(events)-before)
	}

	if _, err := reg.UpdateState("person-1", map[string]any{"occupancy": float64(1)}); err != nil {
		t.Fatalf("UpdateState: %v", err)
	}
	agg.Recompute()
	if len(events) != before+1 || events[len(events)-1] != "device_updated" {
		t.Fatalf("arrival should broadcast one device_updated, got %v", events[before:])
	}
}

func TestStart_ChainsOntoStateChanges(t *testing.T) {
	agg, reg := newTestAggregator(t)
	agg.Start()

	saveDevice(t, reg, &registry.Device{
		ID: "person-1", Name: "Matteo", Type: registry.TypeSensor,
		Capabilities: []string{"occupancy", "presence_feeder"},
		State:        map[string]any{"occupancy": float64(0)},
	})
	// A state change must flow through the chained hook into the count.
	if _, err := reg.UpdateState("person-1", map[string]any{"occupancy": float64(1)}); err != nil {
		t.Fatalf("UpdateState: %v", err)
	}
	if d, _ := reg.GetByID(DeviceID); d.State[StateKey] != 1 {
		t.Errorf("people_home = %v; want 1 via chained OnStateChange", d.State[StateKey])
	}
}

func TestEnsureDevice_HubOwnedAndHidden(t *testing.T) {
	agg, reg := newTestAggregator(t)
	agg.ensureDevice()

	d, err := reg.GetByID(DeviceID)
	if err != nil {
		t.Fatalf("GetByID(%s): %v", DeviceID, err)
	}
	if d.PluginID != "" {
		t.Errorf("PluginID = %q; want empty (hub-owned virtual device)", d.PluginID)
	}
	if !slices.Contains(d.Capabilities, StateKey) {
		t.Errorf("capabilities = %v; want %q", d.Capabilities, StateKey)
	}
	if d.Metadata["hidden"] != true {
		t.Errorf("metadata.hidden = %v; want true (kept off the dashboard grid)", d.Metadata["hidden"])
	}
}
