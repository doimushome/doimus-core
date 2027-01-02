package api

import (
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/doimus/backend/internal/registry"
	"github.com/gofiber/fiber/v2"
)

func TestGetDeviceUsageDaily_CommoditySeries(t *testing.T) {
	reg, store := newTestRegistryWithStore(t)
	seedDevice(t, reg, "water-1", "Water Meter", "")

	base := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	counter := func(value float64) registry.UsageCounter {
		return registry.UsageCounter{
			DeviceID:  "water-1",
			Commodity: "water",
			Metric:    "volume",
			Value:     value,
		}
	}
	if err := store.RecordUsageDelta(counter(100), base); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordUsageDelta(counter(104), base.Add(24*time.Hour)); err != nil {
		t.Fatal(err)
	}

	app := fiber.New()
	dh := &devicesHandler{reg: reg, log: slog.Default()}
	app.Get("/devices/:id/usage/daily", dh.getDeviceUsageDaily)

	resp := doRequest(t, app, http.MethodGet, "/devices/water-1/usage/daily?commodity=water&metric=volume&year=2027&month=1", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	body := decodeBody(t, resp)
	data, ok := body["data"].(map[string]any)
	if !ok {
		t.Fatalf("data = %T", body["data"])
	}
	if data["commodity"] != "water" || data["metric"] != "volume" || data["unit"] != "m³" {
		t.Fatalf("unexpected series metadata: %#v", data)
	}
	points, ok := data["points"].([]any)
	if !ok || len(points) != 1 {
		t.Fatalf("points = %#v", data["points"])
	}
	point := points[0].(map[string]any)
	if point["date"] != "2027-01-02" || point["value"] != float64(4) {
		t.Fatalf("unexpected point: %#v", point)
	}
}

func TestUsagePeriods_CreateAndListSharedYearlyWater(t *testing.T) {
	reg, _ := newTestRegistryWithStore(t)
	seedDevice(t, reg, "shared-water", "Shared Water", "")

	app := fiber.New()
	dh := &devicesHandler{reg: reg, log: slog.Default()}
	app.Post("/devices/:id/usage/periods", dh.upsertDeviceUsagePeriod)
	app.Get("/devices/:id/usage/periods", dh.listDeviceUsagePeriods)

	body := map[string]any{
		"commodity":  "water",
		"metric":     "volume",
		"start_date": "2026-01-01",
		"end_date":   "2026-12-31",
		"usage":      123.4,
		"cost":       184.32,
		"currency":   "EUR",
		"source":     "yearly-bill",
		"label":      "Shared building allocation",
	}
	resp := doRequest(t, app, http.MethodPost, "/devices/shared-water/usage/periods", body)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create status = %d", resp.StatusCode)
	}
	created := decodeBody(t, resp)["data"].(map[string]any)
	if created["usage"] != float64(123.4) || created["source"] != "yearly-bill" {
		t.Fatalf("unexpected created period: %#v", created)
	}

	resp = doRequest(t, app, http.MethodGet, "/devices/shared-water/usage/periods?commodity=water", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list status = %d", resp.StatusCode)
	}
	data := decodeBody(t, resp)["data"].(map[string]any)
	periods := data["periods"].([]any)
	if len(periods) != 1 {
		t.Fatalf("periods = %#v", data["periods"])
	}
}

func TestPostUsagePeriod_RejectsInvalidDateRange(t *testing.T) {
	reg, _ := newTestRegistryWithStore(t)
	seedDevice(t, reg, "water-bad", "Water", "")

	app := fiber.New()
	dh := &devicesHandler{reg: reg, log: slog.Default()}
	app.Post("/devices/:id/usage/periods", dh.upsertDeviceUsagePeriod)

	body := map[string]any{
		"commodity":  "water",
		"start_date": "2026-12-31",
		"end_date":   "2026-01-01",
		"usage":      1,
	}
	resp := doRequest(t, app, http.MethodPost, "/devices/water-bad/usage/periods", body)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", resp.StatusCode)
	}
}
