package api

import (
	"net/http"
	"testing"
	"time"

	"github.com/doimus/backend/internal/registry"
	"github.com/gofiber/fiber/v2"
)

func TestEnergyOverview_PeriodBudgetForecastAndTopConsumer(t *testing.T) {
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
	if err := store.SetEncryptedConfig(configKeyEnergyBudget, "1.00"); err != nil {
		t.Fatalf("budget: %v", err)
	}
	if err := store.SetEncryptedConfig(configKeyEnergyStartDay, "1"); err != nil {
		t.Fatalf("start day: %v", err)
	}

	now := time.Now()
	save := func(id, name string, metadata map[string]any, tariff float64) {
		t.Helper()
		state := map[string]any{}
		if tariff > 0 {
			state["tariff_price_per_kwh"] = tariff
		}
		d := &registry.Device{
			ID: id, Name: name, Type: registry.TypeMeter, PluginID: "test-plugin",
			State: state, Capabilities: []string{"power", "energy"}, Metadata: metadata,
		}
		if err := reg.Save(d); err != nil {
			t.Fatalf("save %s: %v", id, err)
		}
	}
	save("meter-1", "Kitchen plug", nil, 0)
	save("meter-2", "Laundry meter", nil, 0.50)
	save("solar-1", "Solar production", map[string]any{"energy_role": "production"}, 0)

	seed := func(id string, start, end float64) {
		t.Helper()
		if err := store.RecordEnergyDelta(id, start, now.Add(-2*time.Minute)); err != nil {
			t.Fatalf("seed baseline %s: %v", id, err)
		}
		if err := store.RecordEnergyDelta(id, end, now.Add(-time.Minute)); err != nil {
			t.Fatalf("seed delta %s: %v", id, err)
		}
	}
	seed("meter-1", 1000, 1010) // 10 kWh × 0.25
	seed("meter-2", 500, 520)   // 20 kWh × 0.50
	seed("solar-1", 0, 40)      // 40 kWh production

	app := fiber.New()
	app.Get("/energy/overview", energyOverviewHandler(store, reg, nil))
	resp := doRequest(t, app, http.MethodGet, "/energy/overview", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: got %d want 200", resp.StatusCode)
	}
	data := decodeBody(t, resp)["data"].(map[string]any)
	period, ok := data["period"].(map[string]any)
	if !ok {
		t.Fatalf("missing period object in %v", data)
	}

	if got := period["kwh"].(float64); got != 30 {
		t.Errorf("period kwh = %v; want 30", got)
	}
	if got := period["cost"].(float64); got != 12.5 {
		t.Errorf("period cost = %v; want 12.5", got)
	}
	if got := period["self_consumption"].(float64); got != 75 {
		t.Errorf("self_consumption = %v; want 75", got)
	}
	if got := period["budget_state"].(string); got != "over" {
		t.Errorf("budget_state = %q; want over", got)
	}
	if got := period["top_consumer"].(string); got != "Laundry meter" {
		t.Errorf("top_consumer = %q; want Laundry meter", got)
	}
	if got := period["top_consumer_kwh"].(float64); got != 20 {
		t.Errorf("top_consumer_kwh = %v; want 20", got)
	}
	if got := period["top_consumer_cost"].(float64); got != 10 {
		t.Errorf("top_consumer_cost = %v; want 10", got)
	}
	if period["start"].(string) == "" || period["end"].(string) == "" {
		t.Errorf("period start/end missing: %v", period)
	}
	if elapsed := period["elapsed_days"].(float64); elapsed < 1 || elapsed > period["length_days"].(float64) {
		t.Errorf("elapsed_days = %v; length_days = %v", elapsed, period["length_days"])
	}
}
