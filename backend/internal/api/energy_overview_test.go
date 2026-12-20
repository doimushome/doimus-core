package api

import (
	"net/http"
	"testing"
	"time"

	"github.com/doimus/backend/internal/registry"
	"github.com/gofiber/fiber/v2"
)

func TestEnergyOverview_SeparatesProductionAndRanksCosts(t *testing.T) {
	store, err := registry.NewStore(":memory:", "test-secret")
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	reg, err := registry.NewRegistry(store)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	if err := store.SetEncryptedConfig(configKeyEnergyPrice, "0.250000"); err != nil {
		t.Fatalf("price: %v", err)
	}
	if err := store.SetEncryptedConfig(configKeyEnergyCurrency, "EUR"); err != nil {
		t.Fatalf("currency: %v", err)
	}

	now := time.Now()
	save := func(id, name, room string, dtype registry.DeviceType, state, metadata map[string]any) {
		t.Helper()
		if state == nil {
			state = map[string]any{}
		}
		d := &registry.Device{
			ID: id, Name: name, Type: dtype, Room: room, PluginID: "test-plugin",
			State: state, Capabilities: []string{"power", "energy"}, Metadata: metadata,
		}
		if err := reg.Save(d); err != nil {
			t.Fatalf("save %s: %v", id, err)
		}
	}
	save("meter-1", "Kitchen plug", "Kitchen", registry.TypeMeter, nil, nil)
	save("meter-2", "Laundry meter", "Bathroom", registry.TypeMeter,
		map[string]any{"tariff_price_per_kwh": 0.50}, nil)
	save("solar-1", "Solar production", "", registry.TypeMeter, nil,
		map[string]any{"energy_role": "production"})

	seed := func(id string, start, end float64) {
		t.Helper()
		if err := store.RecordEnergyDelta(id, start, now.Add(-2*time.Minute)); err != nil {
			t.Fatalf("seed baseline %s: %v", id, err)
		}
		if err := store.RecordEnergyDelta(id, end, now.Add(-time.Minute)); err != nil {
			t.Fatalf("seed delta %s: %v", id, err)
		}
	}
	seed("meter-1", 1000, 1010) // 10 kWh × 0.25 = 2.50
	seed("meter-2", 500, 520)   // 20 kWh × 0.50 = 10.00
	seed("solar-1", 0, 40)      // 40 kWh × 0.25 = 10.00 production value

	past := now.UTC().Truncate(time.Hour).Add(-2 * time.Hour)
	power := 100.0
	if err := store.RecordDeviceSample(&registry.DeviceSample{
		DeviceID: "meter-1", SampledAt: past, Power: &power,
	}); err != nil {
		t.Fatalf("record sample: %v", err)
	}
	if err := store.RollupDeviceSamples(now); err != nil {
		t.Fatalf("rollups: %v", err)
	}

	app := fiber.New()
	app.Get("/energy/overview", energyOverviewHandler(store, reg, nil))
	resp := doRequest(t, app, http.MethodGet, "/energy/overview", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: got %d want 200", resp.StatusCode)
	}
	body := decodeBody(t, resp)
	data := body["data"].(map[string]any)

	if data["currency"] != "EUR" {
		t.Errorf("currency = %v; want EUR", data["currency"])
	}
	if data["price_per_kwh"] != 0.25 {
		t.Errorf("price_per_kwh = %v; want 0.25", data["price_per_kwh"])
	}

	totals := data["totals"].(map[string]any)
	checks := map[string]float64{
		"consumption_kwh":  30,
		"consumption_cost": 12.5,
		"production_kwh":   40,
		"production_value": 10,
		"net_kwh":          -10,
		"net_cost":         2.5,
	}
	for key, want := range checks {
		if totals[key] != want {
			t.Errorf("totals.%s = %v; want %v", key, totals[key], want)
		}
	}

	devices := data["devices"].([]any)
	if len(devices) != 3 {
		t.Fatalf("devices len = %d; want 3", len(devices))
	}
	first := devices[0].(map[string]any)
	if first["id"] != "meter-2" || first["cost"] != 10.0 || first["role"] != "consumption" {
		t.Errorf("first ranked device = %v; want meter-2 cost 10", first)
	}
	second := devices[1].(map[string]any)
	if second["id"] != "meter-1" || second["cost"] != 2.5 || second["share"] != 33.3 {
		t.Errorf("second ranked device = %v; want meter-1 cost 2.5 share 33.3", second)
	}
	third := devices[2].(map[string]any)
	if third["id"] != "solar-1" || third["role"] != "production" || third["cost"] != 10.0 {
		t.Errorf("third ranked device = %v; want solar-1 production 10", third)
	}

	daily := data["daily"].([]any)
	if len(daily) != 1 {
		t.Fatalf("daily len = %d; want 1", len(daily))
	}
	day := daily[0].(map[string]any)
	if day["day"] != float64(now.Day()) ||
		day["consumption_kwh"] != 30.0 || day["production_kwh"] != 40.0 || day["cost"] != 12.5 {
		t.Errorf("daily[0] = %v", day)
	}

	hourly := data["hourly"].([]any)
	if len(hourly) != 24 {
		t.Fatalf("hourly len = %d; want 24", len(hourly))
	}
	found := false
	for _, raw := range hourly {
		entry := raw.(map[string]any)
		if entry["samples"].(float64) > 0 {
			found = true
			if entry["avg_w"] != 100.0 {
				t.Errorf("hourly avg_w = %v; want 100", entry["avg_w"])
			}
		}
	}
	if !found {
		t.Error("expected at least one hourly rollup entry")
	}
}

func TestEnergyOverview_EmptyHasZeroTotals(t *testing.T) {
	store, err := registry.NewStore(":memory:", "")
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	reg, err := registry.NewRegistry(store)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	app := fiber.New()
	app.Get("/energy/overview", energyOverviewHandler(store, reg, nil))
	resp := doRequest(t, app, http.MethodGet, "/energy/overview", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: got %d want 200", resp.StatusCode)
	}
	data := decodeBody(t, resp)["data"].(map[string]any)
	if len(data["devices"].([]any)) != 0 || len(data["daily"].([]any)) != 0 {
		t.Errorf("expected empty devices/daily: %v", data)
	}
	if len(data["hourly"].([]any)) != 24 {
		t.Errorf("expected 24 hourly buckets, got %d", len(data["hourly"].([]any)))
	}
}
