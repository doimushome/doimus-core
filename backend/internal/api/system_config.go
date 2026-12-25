package api

import (
	"fmt"
"log/slog"

	"github.com/doimus/backend/internal/registry"
	"github.com/gofiber/fiber/v2"
)

const (
	configKeyAPIKey      = "weather_api_key"
	configKeyUnits       = "weather_units"
	configKeyLanguage    = "weather_language"
	configKeyPollSeconds = "weather_poll_seconds"

	configKeyEnergyPrice    = "energy_price_per_kwh"
	configKeyEnergyCurrency = "energy_currency"
	configKeyEnergyBudget   = "energy_monthly_budget"
	configKeyEnergyStartDay = "energy_billing_start_day"
)

// getWeatherConfigHandler returns weather configuration from store.
// GET /api/v1/system/config/weather
//
// Latitude/longitude are the hub's own coordinates (shared with sun position,
// sunrise/sunset triggers and adaptive lighting) — the weather screen is
// simply where users set them today. Reads fall back to the legacy weather_*
// keys; the response shape is unchanged.
func getWeatherConfigHandler(store *registry.Store) fiber.Handler {
	return func(c *fiber.Ctx) error {
		apiKey, _ := store.GetEncryptedConfig(configKeyAPIKey)
		lat, lon, _ := store.GetHubCoordinates()
		units, _ := store.GetEncryptedConfig(configKeyUnits)
		language, _ := store.GetEncryptedConfig(configKeyLanguage)
		pollSec, _ := store.GetEncryptedConfig(configKeyPollSeconds)

		shownKey := apiKey
		if apiKey != "" {
			shownKey = registry.SecretSentinel
		}

		return ok(c, fiber.Map{
			"api_key":      shownKey,
			"latitude":     fmt.Sprintf("%.6f", lat),
			"longitude":    fmt.Sprintf("%.6f", lon),
			"units":        units,
			"language":     language,
			"poll_seconds": pollSec,
		})
	}
}

// setWeatherConfigHandler saves weather configuration.
// PUT /api/v1/system/config/weather
func setWeatherConfigHandler(store *registry.Store, log *slog.Logger) fiber.Handler {
	return func(c *fiber.Ctx) error {
		var body struct {
			APIKey      string  `json:"api_key"`
			Latitude    float64 `json:"latitude"`
			Longitude   float64 `json:"longitude"`
			Units       string  `json:"units"`
			Language    string  `json:"language"`
			PollSeconds int     `json:"poll_seconds"`
		}
		if err := c.BodyParser(&body); err != nil {
			return badRequest(c, "invalid request body")
		}

		saves := map[string]string{
			configKeyUnits:    body.Units,
			configKeyLanguage: body.Language,
		}
		// The sentinel means "the user did not touch the key" — keep the stored
		// one rather than overwriting it with the placeholder.
		if body.APIKey != "" && !registry.IsSecretSentinel(body.APIKey) {
			saves[configKeyAPIKey] = body.APIKey
		}
		// Coordinates land on the hub_* keys — the weather screen is where
		// users set the position, but it belongs to the hub, not the forecast.
		if body.Latitude != 0 || body.Longitude != 0 {
			lat, lon, _ := store.GetHubCoordinates()
			if body.Latitude != 0 {
				lat = body.Latitude
			}
			if body.Longitude != 0 {
				lon = body.Longitude
			}
			if err := store.SetHubCoordinates(lat, lon); err != nil {
				return serverError(c, log, err)
			}
		}
		if body.PollSeconds > 0 {
			saves[configKeyPollSeconds] = fmt.Sprintf("%d", body.PollSeconds)
		}

		for k, v := range saves {
			if v == "" {
				continue
			}
			if err := store.SetEncryptedConfig(k, v); err != nil {
				return serverError(c, log, err)
			}
		}

		return ok(c, fiber.Map{"updated": true})
	}
}

// getEnergyConfigHandler returns the hub-wide energy tariff configuration.
// GET /api/v1/system/config/energy
func getEnergyConfigHandler(store *registry.Store) fiber.Handler {
	return func(c *fiber.Ctx) error {
		price, _ := store.GetEncryptedConfig(configKeyEnergyPrice)
		currency, _ := store.GetEncryptedConfig(configKeyEnergyCurrency)
		budget, _ := store.GetEncryptedConfig(configKeyEnergyBudget)
		startDay, _ := store.GetEncryptedConfig(configKeyEnergyStartDay)

		return ok(c, fiber.Map{
			"price_per_kwh":     price,
			"currency":          currency,
			"monthly_budget":    budget,
			"billing_start_day": startDay,
		})
	}
}

// setEnergyConfigHandler saves the hub-wide energy tariff configuration.
// PUT /api/v1/system/config/energy
func setEnergyConfigHandler(store *registry.Store, log *slog.Logger) fiber.Handler {
	return func(c *fiber.Ctx) error {
		var body struct {
			PricePerKwh    float64  `json:"price_per_kwh"`
			Currency       string   `json:"currency"`
			MonthlyBudget  *float64 `json:"monthly_budget"`
			BillingStartDay *int    `json:"billing_start_day"`
		}
		if err := c.BodyParser(&body); err != nil {
			return badRequest(c, "invalid request body")
		}
		if body.PricePerKwh < 0 {
			return badRequest(c, "price_per_kwh must not be negative")
		}
		if body.MonthlyBudget != nil && *body.MonthlyBudget < 0 {
			return badRequest(c, "monthly_budget must not be negative")
		}
		if body.BillingStartDay != nil && (*body.BillingStartDay < 1 || *body.BillingStartDay > 28) {
			return badRequest(c, "billing_start_day must be between 1 and 28")
		}

		saves := map[string]string{}
		if body.PricePerKwh > 0 {
			saves[configKeyEnergyPrice] = fmt.Sprintf("%.6f", body.PricePerKwh)
		}
		if body.Currency != "" {
			saves[configKeyEnergyCurrency] = body.Currency
		}
		if body.MonthlyBudget != nil {
			saves[configKeyEnergyBudget] = fmt.Sprintf("%.2f", *body.MonthlyBudget)
		}
		if body.BillingStartDay != nil {
			saves[configKeyEnergyStartDay] = fmt.Sprintf("%d", *body.BillingStartDay)
		}

		for k, v := range saves {
			if err := store.SetEncryptedConfig(k, v); err != nil {
				return serverError(c, log, err)
			}
		}

		return ok(c, fiber.Map{"updated": true})
	}
}
