package registry

import (
	"testing"

	"github.com/doimus/backend/internal/coerce"
)

// End-to-end through the real ingest path: a plugin state update carrying the
// cumulative register, the way UpdateState receives it. This is the path the
// reported freeze actually travelled, so the delta has to come out of it
// without the plugin or the store being stubbed.
func TestUpdateState_EnergyRegisterAccumulatesFromPluginState(t *testing.T) {
	reg := newTestRegistry(t)

	dev := &Device{
		ID:    "contatore-e2e",
		Name:  "Contatore",
		Type:  "outlet",
		State: map[string]any{},
	}
	if err := reg.Save(dev); err != nil {
		t.Fatalf("Save: %v", err)
	}

	// The plugin publishes kWh: 6.6 arrives as 6.6, having been scaled from the
	// device's raw count upstream.
	if _, err := reg.UpdateState(dev.ID, map[string]any{
		"energy": 0.9,
		"power":  3577.2,
	}); err != nil {
		t.Fatalf("UpdateState: %v", err)
	}

	// recordSample is throttled to one sample per 30s per device, so clear the
	// throttle to let the next reading through the same path a later poll would
	// take. The accumulator must see the delta, not the cadence.
	reg.mu.Lock()
	delete(reg.lastSample, dev.ID)
	reg.mu.Unlock()

	if _, err := reg.UpdateState(dev.ID, map[string]any{
		"energy": 6.6,
		"power":  3577.2,
	}); err != nil {
		t.Fatalf("UpdateState: %v", err)
	}

	monthly, err := reg.GetMonthlyEnergy(dev.ID)
	if err != nil {
		t.Fatalf("GetMonthlyEnergy: %v", err)
	}
	if len(monthly) != 1 {
		t.Fatalf("monthly entries: got %d want 1", len(monthly))
	}
	if got := monthly[0].KWh; got < 5.69 || got > 5.71 {
		t.Errorf("monthly kWh: got %v want ~5.7 (consumption since baseline)", got)
	}
}

// The register must survive the round trip through the hub unchanged: what the
// app reads as "total consumed" is this value, so a scale or unit slip between
// the plugin and the store would show up here.
func TestUpdateState_EnergyRegisterValueIsPreservedExactly(t *testing.T) {
	reg := newTestRegistry(t)

	dev := &Device{
		ID:    "contatore-value",
		Name:  "Contatore",
		Type:  "outlet",
		State: map[string]any{},
	}
	if err := reg.Save(dev); err != nil {
		t.Fatalf("Save: %v", err)
	}

	if _, err := reg.UpdateState(dev.ID, map[string]any{
		"energy": 0.9,
	}); err != nil {
		t.Fatalf("UpdateState: %v", err)
	}

	got, err := reg.GetByID(dev.ID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	v, ok := coerce.Float(got.State["energy"])
	if !ok {
		t.Fatalf("energy missing or non-numeric in stored state: %#v", got.State["energy"])
	}
	if v != 0.9 {
		t.Errorf("stored energy: got %v want 0.9", v)
	}

	// The baseline recorded for this device must be the same 0.9 — a mismatch
	// here is what would make the next delta wrong.
	var last float64
	err = reg.store.db.QueryRow(
		`SELECT last_energy FROM device_energy_tracker WHERE device_id = ?`, dev.ID,
	).Scan(&last)
	if err != nil {
		t.Fatalf("read tracker: %v", err)
	}
	if last != 0.9 {
		t.Errorf("tracker baseline: got %v want 0.9", last)
	}
}
