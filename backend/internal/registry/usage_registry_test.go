package registry

import (
	"testing"
	"time"
)

func TestRegistryUpdateState_RecordsWaterVolumeUsage(t *testing.T) {
	store := newTestStore(t)
	reg, err := NewRegistry(store)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}

	device := &Device{
		ID:           "water-meter",
		Name:         "Water Meter",
		Type:         TypeMeter,
		Capabilities: []string{"water_volume"},
		State:        map[string]any{"water_volume": 100.0},
	}
	if err := reg.Save(device); err != nil {
		t.Fatalf("save baseline: %v", err)
	}

	// Plugin polls are minutes apart; bypass the 30s sample throttle so the
	// second cumulative reading is processed in this test.
	reg.mu.Lock()
	reg.lastSample[device.ID] = time.Now().Add(-time.Minute)
	reg.mu.Unlock()

	if _, err := reg.UpdateState(device.ID, map[string]any{"water_volume": 104.0}); err != nil {
		t.Fatalf("update state: %v", err)
	}

	now := time.Now()
	daily, err := store.GetDailyUsage(device.ID, CommodityWater, "volume", now.Year(), int(now.Month()))
	if err != nil {
		t.Fatalf("daily usage: %v", err)
	}
	if len(daily) != 1 || daily[0].Value != 4 || daily[0].Unit != "m³" {
		t.Fatalf("unexpected daily usage: %#v", daily)
	}

	monthly, err := store.GetMonthlyUsage(device.ID, CommodityWater, "volume", 12)
	if err != nil {
		t.Fatalf("monthly usage: %v", err)
	}
	if len(monthly) != 1 || monthly[0].Value != 4 {
		t.Fatalf("unexpected monthly usage: %#v", monthly)
	}
}
