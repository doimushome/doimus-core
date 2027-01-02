package api

import (
	"strconv"
	"time"

	"github.com/doimus/backend/internal/registry"
	"github.com/gofiber/fiber/v2"
)

type usageSeriesResponse struct {
	DeviceID  string `json:"device_id"`
	Commodity string `json:"commodity"`
	Metric    string `json:"metric"`
	Unit      string `json:"unit"`
	Year      int    `json:"year,omitempty"`
	Month     int    `json:"month,omitempty"`
	Points    any    `json:"points"`
}

func resolveUsageMetric(c *fiber.Ctx) (commodity, metric, unit string, err error) {
	commodity = c.Query("commodity")
	defaultMetric, _, ok := registry.UsageCommodityDefaults(commodity)
	if !ok {
		return "", "", "", fiber.NewError(fiber.StatusBadRequest, "unsupported commodity")
	}

	metric = c.Query("metric", defaultMetric)
	if !registry.ValidUsageMetric(commodity, metric) {
		return "", "", "", fiber.NewError(fiber.StatusBadRequest, "unsupported commodity/metric pair")
	}

	unit = registry.UsageUnit(commodity, metric)
	if unit == "" {
		return "", "", "", fiber.NewError(fiber.StatusBadRequest, "unsupported commodity/metric unit")
	}
	return commodity, metric, unit, nil
}

func usageMonth(c *fiber.Ctx) (year, month int) {
	now := time.Now()
	year, month = now.Year(), int(now.Month())
	if y, parseErr := strconv.Atoi(c.Query("year")); parseErr == nil && y > 0 {
		year = y
	}
	if m, parseErr := strconv.Atoi(c.Query("month")); parseErr == nil && m >= 1 && m <= 12 {
		month = m
	}
	return year, month
}

// getDeviceUsageDaily returns commodity-aware daily usage for a month.
// GET /api/v1/devices/:id/usage/daily?commodity=water&metric=volume&year=2027&month=1
func (h *devicesHandler) getDeviceUsageDaily(c *fiber.Ctx) error {
	id := c.Params("id")
	if _, err := h.reg.GetByID(id); err != nil {
		return notFound(c, "device not found")
	}

	commodity, metric, unit, err := resolveUsageMetric(c)
	if err != nil {
		return badRequest(c, err.Error())
	}
	year, month := usageMonth(c)

	points, err := h.reg.GetDailyUsage(id, commodity, metric, year, month)
	if err != nil {
		return serverError(c, h.log, err)
	}
	return ok(c, usageSeriesResponse{
		DeviceID:  id,
		Commodity: commodity,
		Metric:    metric,
		Unit:      unit,
		Year:      year,
		Month:     month,
		Points:    points,
	})
}

// getDeviceUsageMonthly returns commodity-aware monthly usage.
// GET /api/v1/devices/:id/usage/monthly?commodity=gas&metric=volume&limit=24
func (h *devicesHandler) getDeviceUsageMonthly(c *fiber.Ctx) error {
	id := c.Params("id")
	if _, err := h.reg.GetByID(id); err != nil {
		return notFound(c, "device not found")
	}

	commodity, metric, unit, err := resolveUsageMetric(c)
	if err != nil {
		return badRequest(c, err.Error())
	}
	limit := 24
	if l, parseErr := strconv.Atoi(c.Query("limit")); parseErr == nil && l > 0 && l <= 120 {
		limit = l
	}

	points, err := h.reg.GetMonthlyUsage(id, commodity, metric, limit)
	if err != nil {
		return serverError(c, h.log, err)
	}
	return ok(c, usageSeriesResponse{
		DeviceID:  id,
		Commodity: commodity,
		Metric:    metric,
		Unit:      unit,
		Points:    points,
	})
}

// listDeviceUsagePeriods returns explicit bill/allocation periods.
// GET /api/v1/devices/:id/usage/periods?commodity=water
func (h *devicesHandler) listDeviceUsagePeriods(c *fiber.Ctx) error {
	id := c.Params("id")
	if _, err := h.reg.GetByID(id); err != nil {
		return notFound(c, "device not found")
	}

	commodity := c.Query("commodity")
	if commodity != "" {
		if _, _, ok := registry.UsageCommodityDefaults(commodity); !ok {
			return badRequest(c, "unsupported commodity")
		}
	}
	limit := 100
	if l, err := strconv.Atoi(c.Query("limit")); err == nil && l > 0 && l <= 500 {
		limit = l
	}

	periods, err := h.reg.ListUsagePeriods(id, commodity, limit)
	if err != nil {
		return serverError(c, h.log, err)
	}
	return ok(c, fiber.Map{"device_id": id, "commodity": commodity, "periods": periods})
}

// upsertDeviceUsagePeriod records a bill or shared allocation period.
// POST /api/v1/devices/:id/usage/periods
func (h *devicesHandler) upsertDeviceUsagePeriod(c *fiber.Ctx) error {
	id := c.Params("id")
	if _, err := h.reg.GetByID(id); err != nil {
		return notFound(c, "device not found")
	}

	var period registry.UsagePeriod
	if err := c.BodyParser(&period); err != nil {
		return badRequest(c, "invalid usage period body")
	}

	period.DeviceID = id
	if period.Commodity == "" {
		period.Commodity = c.Query("commodity")
	}
	defaultMetric, _, ok := registry.UsageCommodityDefaults(period.Commodity)
	if !ok {
		return badRequest(c, "commodity must be one of electricity, gas or water")
	}
	if period.Metric == "" {
		period.Metric = defaultMetric
	}
	if !registry.ValidUsageMetric(period.Commodity, period.Metric) {
		return badRequest(c, "unsupported commodity/metric pair")
	}
	if period.Source == "" {
		period.Source = "manual"
	}
	if period.Usage < 0 {
		return badRequest(c, "usage cannot be negative")
	}
	if _, err := time.Parse("2006-01-02", period.StartDate); err != nil {
		return badRequest(c, "start_date must be YYYY-MM-DD")
	}
	if _, err := time.Parse("2006-01-02", period.EndDate); err != nil {
		return badRequest(c, "end_date must be YYYY-MM-DD")
	}
	if period.EndDate < period.StartDate {
		return badRequest(c, "end_date cannot be before start_date")
	}

	if err := h.reg.SaveUsagePeriod(&period); err != nil {
		return serverError(c, h.log, err)
	}
	return created(c, period)
}
