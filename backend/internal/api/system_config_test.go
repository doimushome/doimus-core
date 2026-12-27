package api

import (
"log/slog"
	"net/http"
	"testing"

	"github.com/doimus/backend/internal/registry"
	"github.com/gofiber/fiber/v2"
)

func newTestStoreWithConfig(t *testing.T, data map[string]string) *registry.Store {
	t.Helper()
	store, err := registry.NewStore(":memory:", "test-secret")
	if err != nil {
		t.Fatalf("registry.NewStore: %v", err)
	}
	for k, v := range data {
		if err := store.SetEncryptedConfig(k, v); err != nil {
			t.Fatalf("SetEncryptedConfig(%s): %v", k, err)
		}
	}
	return store
}

func TestGetWeatherConfigHandler_ReturnsValues(t *testing.T) {
	store := newTestStoreWithConfig(t, map[string]string{
		"weather_api_key":      "owm-key",
		"hub_latitude":         "45.0",
		"hub_longitude":        "9.0",
		"weather_language":     "it",
		"weather_poll_seconds": "120",
	})
	app := fiber.New()
	app.Get("/api/v1/system/config/weather", getWeatherConfigHandler(store))

	resp := doRequest(t, app, http.MethodGet, "/api/v1/system/config/weather", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: got %d want 200", resp.StatusCode)
	}

	body := decodeBody(t, resp)
	data := body["data"].(map[string]any)
	// The key is a third-party secret: it must not travel back to the client.
	if data["api_key"] != registry.SecretSentinel {
		t.Errorf("api_key = %v; want the secret sentinel", data["api_key"])
	}
	if data["latitude"] != "45.000000" {
		t.Errorf("latitude = %v; want 45.000000", data["latitude"])
	}
	if _, ok := data["units"]; ok {
		t.Errorf("units key should not be exposed: temperatures are stored in Celsius")
	}
}

// Legacy weather_* keys still feed the response until the hub is re-saved.
func TestGetWeatherConfigHandler_FallsBackToLegacyKeys(t *testing.T) {
	store := newTestStoreWithConfig(t, map[string]string{
		"weather_latitude":  "45.0",
		"weather_longitude": "9.0",
	})
	app := fiber.New()
	app.Get("/api/v1/system/config/weather", getWeatherConfigHandler(store))

	resp := doRequest(t, app, http.MethodGet, "/api/v1/system/config/weather", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: got %d want 200", resp.StatusCode)
	}

	body := decodeBody(t, resp)
	data := body["data"].(map[string]any)
	if data["latitude"] != "45.000000" {
		t.Errorf("latitude = %v; want 45.000000 (legacy fallback)", data["latitude"])
	}
}

// A save that carries the sentinel back unchanged must keep the stored key.
func TestSetWeatherConfigHandler_KeepsStoredKeyOnSentinel(t *testing.T) {
	store := newTestStoreWithConfig(t, map[string]string{
		"weather_api_key": "owm-key",
	})
	app := fiber.New()
	app.Put("/api/v1/system/config/weather", setWeatherConfigHandler(store, slog.Default()))
	app.Get("/api/v1/system/config/weather", getWeatherConfigHandler(store))

	body := map[string]any{
		"api_key": registry.SecretSentinel,
		"units":   "metric",
	}
	resp := doRequest(t, app, http.MethodPut, "/api/v1/system/config/weather", body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: got %d want 200", resp.StatusCode)
	}

	stored, err := store.GetEncryptedConfig("weather_api_key")
	if err != nil {
		t.Fatalf("GetEncryptedConfig: %v", err)
	}
	if stored != "owm-key" {
		t.Errorf("stored key = %q; want owm-key", stored)
	}
}

// A save with a real key replaces the stored one.
func TestSetWeatherConfigHandler_ReplacesKey(t *testing.T) {
	store := newTestStoreWithConfig(t, map[string]string{
		"weather_api_key": "owm-key",
	})
	app := fiber.New()
	app.Put("/api/v1/system/config/weather", setWeatherConfigHandler(store, slog.Default()))

	body := map[string]any{"api_key": "new-key", "units": "metric"}
	resp := doRequest(t, app, http.MethodPut, "/api/v1/system/config/weather", body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: got %d want 200", resp.StatusCode)
	}

	stored, _ := store.GetEncryptedConfig("weather_api_key")
	if stored != "new-key" {
		t.Errorf("stored key = %q; want new-key", stored)
	}
}

func TestGetWeatherConfigHandler_EmptyConfig(t *testing.T) {
	store := newTestStoreWithConfig(t, map[string]string{})
	app := fiber.New()
	app.Get("/api/v1/system/config/weather", getWeatherConfigHandler(store))

	resp := doRequest(t, app, http.MethodGet, "/api/v1/system/config/weather", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: got %d want 200", resp.StatusCode)
	}

	body := decodeBody(t, resp)
	data := body["data"].(map[string]any)
	if data["api_key"] != "" {
		t.Errorf("api_key = %v; want empty", data["api_key"])
	}
}

func TestSetWeatherConfigHandler_Saves(t *testing.T) {
	store := newTestStoreWithConfig(t, map[string]string{})
	app := fiber.New()
	app.Put("/api/v1/system/config/weather", setWeatherConfigHandler(store, slog.New(slog.DiscardHandler)))

	body := map[string]any{
		"api_key":      "new-key",
		"latitude":     46.0,
		"longitude":    10.0,
		"units":        "imperial",
		"language":     "de",
		"poll_seconds": 300,
	}
	resp := doRequest(t, app, http.MethodPut, "/api/v1/system/config/weather", body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: got %d want 200", resp.StatusCode)
	}

	lat, _ := store.GetEncryptedConfig("hub_latitude")
	if lat != "46.000000" {
		t.Errorf("stored latitude = %q; want 46.000000", lat)
	}
	if units, _ := store.GetEncryptedConfig("weather_units"); units != "" {
		t.Errorf("stored units = %q; want empty (Celsius is always stored)", units)
	}
	poll, _ := store.GetEncryptedConfig("weather_poll_seconds")
	if poll != "300" {
		t.Errorf("stored poll_seconds = %q; want 300", poll)
	}
}

func TestSetWeatherConfigHandler_InvalidBody(t *testing.T) {
	store := newTestStoreWithConfig(t, map[string]string{})
	app := fiber.New(fiber.Config{ErrorHandler: func(c *fiber.Ctx, err error) error {
		code := fiber.StatusInternalServerError
		if e, ok := err.(*fiber.Error); ok {
			code = e.Code
		}
		msg := err.Error()
		return c.Status(code).JSON(apiResponse{Error: &msg})
	}})
	app.Put("/api/v1/system/config/weather", setWeatherConfigHandler(store, slog.New(slog.DiscardHandler)))

	req := rawRequest(t, http.MethodPut, "/api/v1/system/config/weather", "not-json")
	resp, err := app.Test(req, -1)
	if err != nil {
		t.Fatalf("app.Test: %v", err)
	}
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status: got %d want 400 for invalid body", resp.StatusCode)
	}
}

func TestGetEnergyConfigHandler_ReturnsValues(t *testing.T) {
	store := newTestStoreWithConfig(t, map[string]string{
		"energy_price_per_kwh": "0.250000",
		"energy_currency":      "EUR",
	})
	app := fiber.New()
	app.Get("/api/v1/system/config/energy", getEnergyConfigHandler(store))

	resp := doRequest(t, app, http.MethodGet, "/api/v1/system/config/energy", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: got %d want 200", resp.StatusCode)
	}

	body := decodeBody(t, resp)
	data := body["data"].(map[string]any)
	if data["price_per_kwh"] != "0.250000" {
		t.Errorf("price_per_kwh = %v; want 0.250000", data["price_per_kwh"])
	}
	if data["currency"] != "EUR" {
		t.Errorf("currency = %v; want EUR", data["currency"])
	}
}

func TestGetEnergyConfigHandler_EmptyConfig(t *testing.T) {
	store := newTestStoreWithConfig(t, map[string]string{})
	app := fiber.New()
	app.Get("/api/v1/system/config/energy", getEnergyConfigHandler(store))

	resp := doRequest(t, app, http.MethodGet, "/api/v1/system/config/energy", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: got %d want 200", resp.StatusCode)
	}

	body := decodeBody(t, resp)
	data := body["data"].(map[string]any)
	if data["price_per_kwh"] != "" {
		t.Errorf("price_per_kwh = %v; want empty", data["price_per_kwh"])
	}
}

func TestSetEnergyConfigHandler_Saves(t *testing.T) {
	store := newTestStoreWithConfig(t, map[string]string{})
	app := fiber.New()
	app.Put("/api/v1/system/config/energy", setEnergyConfigHandler(store, slog.New(slog.DiscardHandler)))

	body := map[string]any{
		"price_per_kwh": 0.3,
		"currency":      "EUR",
	}
	resp := doRequest(t, app, http.MethodPut, "/api/v1/system/config/energy", body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: got %d want 200", resp.StatusCode)
	}

	price, _ := store.GetEncryptedConfig("energy_price_per_kwh")
	if price != "0.300000" {
		t.Errorf("stored price_per_kwh = %q; want 0.300000", price)
	}
	currency, _ := store.GetEncryptedConfig("energy_currency")
	if currency != "EUR" {
		t.Errorf("stored currency = %q; want EUR", currency)
	}
}

func TestSetEnergyConfigHandler_NegativePriceRejected(t *testing.T) {
	store := newTestStoreWithConfig(t, map[string]string{})
	app := fiber.New()
	app.Put("/api/v1/system/config/energy", setEnergyConfigHandler(store, slog.New(slog.DiscardHandler)))

	body := map[string]any{"price_per_kwh": -1.0}
	resp := doRequest(t, app, http.MethodPut, "/api/v1/system/config/energy", body)
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status: got %d want 400 for negative price", resp.StatusCode)
	}
	val, _ := store.GetEncryptedConfig("energy_price_per_kwh")
	if val != "" {
		t.Errorf("price stored despite rejection: %v", val)
	}
}
