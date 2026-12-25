package api

import (
	"fmt"
	"log/slog"
	"math"
	"sort"
	"strconv"
	"time"

	"github.com/doimus/backend/internal/coerce"
	"github.com/doimus/backend/internal/registry"
	"github.com/gofiber/fiber/v2"
)

type energyOverviewDevice struct {
	ID          string  `json:"id"`
	Name        string  `json:"name"`
	Room        string  `json:"room,omitempty"`
	Role        string  `json:"role"`
	KWh         float64 `json:"kwh"`
	Cost        float64 `json:"cost"`
	PricePerKWh float64 `json:"price_per_kwh"`
	Share       float64 `json:"share"`
}

type energyOverviewHour struct {
	Hour    int     `json:"hour"`
	AvgW    float64 `json:"avg_w"`
	Samples int     `json:"samples"`
}

type energyOverviewTotals struct {
	ConsumptionKWh  float64 `json:"consumption_kwh"`
	ConsumptionCost float64 `json:"consumption_cost"`
	ProductionKWh   float64 `json:"production_kwh"`
	ProductionValue float64 `json:"production_value"`
	NetKWh          float64 `json:"net_kwh"`
	NetCost         float64 `json:"net_cost"`
}

// energyOverviewPeriod carries the billing-period cost/forecast summary that
// Energy Advisor used to compute as a separate intelligence.
type energyOverviewPeriod struct {
	Start           string  `json:"start"`
	End             string  `json:"end"`
	ElapsedDays     int     `json:"elapsed_days"`
	LengthDays      int     `json:"length_days"`
	KWh             float64 `json:"kwh"`
	Cost            float64 `json:"cost"`
	ForecastKWh     float64 `json:"forecast_kwh"`
	ForecastCost    float64 `json:"forecast_cost"`
	Budget          float64 `json:"budget"`
	BudgetState     string  `json:"budget_state"`
	BudgetLeft      float64 `json:"budget_left"`
	SelfConsumption int     `json:"self_consumption"`
	TopConsumer     string  `json:"top_consumer"`
	TopConsumerKWh  float64 `json:"top_consumer_kwh"`
	TopConsumerCost float64 `json:"top_consumer_cost"`
}

type energyOverviewResponse struct {
	Year        int                    `json:"year"`
	Month       int                    `json:"month"`
	Currency    string                 `json:"currency"`
	PricePerKWh float64                `json:"price_per_kwh"`
	Totals      energyOverviewTotals   `json:"totals"`
	Devices     []energyOverviewDevice `json:"devices"`
	Hourly      []energyOverviewHour   `json:"hourly"`
	Period      energyOverviewPeriod   `json:"period"`
}

// energyOverviewHandler returns a month overview for the Energy screen:
// consumption vs production totals, per-device cost ranking and the hourly
// power profile over the last 7 days.
// GET /api/v1/energy/overview?year=2026&month=12
func energyOverviewHandler(store *registry.Store, reg *registry.Registry, log *slog.Logger) fiber.Handler {
	return func(c *fiber.Ctx) error {
		now := time.Now()
		year, month := now.Year(), int(now.Month())
		if y, err := strconv.Atoi(c.Query("year")); err == nil && y > 0 {
			year = y
		}
		if m, err := strconv.Atoi(c.Query("month")); err == nil && m >= 1 && m <= 12 {
			month = m
		}

		hubPrice := energyPriceFromStore(store)
		currency := ""
		monthly := map[string]float64{}
		if store != nil {
			currency, _ = store.GetEncryptedConfig(configKeyEnergyCurrency)
			if m, err := store.GetMonthlyTotals(year, month); err == nil {
				monthly = m
			} else if log != nil {
				log.Warn("energy overview: monthly totals", "error", err)
			}
		}

		devices := reg.GetAll()
		byID := make(map[string]*registry.Device, len(devices))
		for _, d := range devices {
			byID[d.ID] = d
		}

		var consumptionKWh, productionKWh float64
		rows := make([]energyOverviewDevice, 0, len(monthly))
		for id, kwh := range monthly {
			if kwh <= 0 {
				continue
			}
			d := byID[id]
			if d == nil {
				continue
			}
			role := d.EnergyRole()
			price := deviceEnergyPrice(d, hubPrice)
			cost := 0.0
			if usablePrice(price) {
				cost = round2(kwh * price)
			}
			if role == registry.EnergyRoleProduction {
				productionKWh += kwh
			} else {
				consumptionKWh += kwh
			}
			rows = append(rows, energyOverviewDevice{
				ID:          d.ID,
				Name:        d.Name,
				Room:        d.Room,
				Role:        role,
				KWh:         round2(kwh),
				Cost:        cost,
				PricePerKWh: price,
			})
		}

		for i := range rows {
			if rows[i].Role != registry.EnergyRoleProduction && consumptionKWh > 0 {
				rows[i].Share = round1(rows[i].KWh / consumptionKWh * 100)
			}
		}
		sort.Slice(rows, func(i, j int) bool {
			if (rows[i].Role == registry.EnergyRoleProduction) != (rows[j].Role == registry.EnergyRoleProduction) {
				return rows[i].Role != registry.EnergyRoleProduction
			}
			if rows[i].Cost != rows[j].Cost {
				return rows[i].Cost > rows[j].Cost
			}
			if rows[i].KWh != rows[j].KWh {
				return rows[i].KWh > rows[j].KWh
			}
			return rows[i].Name < rows[j].Name
		})

		var consumptionCost, productionValue float64
		for _, row := range rows {
			if row.Role == registry.EnergyRoleProduction {
				productionValue += row.Cost
			} else {
				consumptionCost += row.Cost
			}
		}
		totals := energyOverviewTotals{
			ConsumptionKWh:  round2(consumptionKWh),
			ConsumptionCost: round2(consumptionCost),
			ProductionKWh:   round2(productionKWh),
			ProductionValue: round2(productionValue),
			NetKWh:          round2(consumptionKWh - productionKWh),
			NetCost:         round2(consumptionCost - productionValue),
		}

		type hourAccum struct {
			sum   float64
			count int
		}
		var hours [24]hourAccum
		since := now.Add(-7 * 24 * time.Hour)
		for _, d := range devices {
			if d.EnergyRole() == registry.EnergyRoleProduction || !hasPowerTelemetry(d) {
				continue
			}
			points, err := reg.GetRollups(d.ID, "power", since)
			if err != nil {
				continue
			}
			for _, point := range points {
				at, err := time.Parse(time.RFC3339, point.BucketAt)
				if err != nil {
					continue
				}
				h := at.Local().Hour()
				hours[h].sum += point.Avg
				hours[h].count++
			}
		}
		hourly := make([]energyOverviewHour, 24)
		for h := 0; h < 24; h++ {
			avg := 0.0
			if hours[h].count > 0 {
				avg = round1(hours[h].sum / float64(hours[h].count))
			}
			hourly[h] = energyOverviewHour{Hour: h, AvgW: avg, Samples: hours[h].count}
		}

		return ok(c, energyOverviewResponse{
			Year:        year,
			Month:       month,
			Currency:    currency,
			PricePerKWh: hubPrice,
			Totals:      totals,
			Devices:     rows,
			Hourly:      hourly,
			Period:      buildEnergyPeriod(store, reg, now),
		})
	}
}

func hasPowerTelemetry(d *registry.Device) bool {
	if d.Type == registry.TypeMeter {
		return true
	}
	if _, ok := d.State["power"]; ok {
		return true
	}
	for _, cap := range d.Capabilities {
		if cap == "power" || cap == "energy" {
			return true
		}
	}
	return false
}

func energyPriceFromStore(store *registry.Store) float64 {
	if store == nil {
		return 0
	}
	raw, err := store.GetEncryptedConfig(configKeyEnergyPrice)
	if err != nil || raw == "" {
		return 0
	}
	price, err := strconv.ParseFloat(raw, 64)
	if err != nil || !usablePrice(price) {
		return 0
	}
	return price
}

func deviceEnergyPrice(d *registry.Device, hubPrice float64) float64 {
	if d != nil && d.State != nil {
		if price, ok := coerce.Float(d.State["tariff_price_per_kwh"]); ok && usablePrice(price) {
			return price
		}
	}
	return hubPrice
}

func round1(v float64) float64 {
	return math.Round(v*10) / 10
}

// energyBudgetFromStore returns the configured monthly energy budget, or 0
// when no budget is set.
func energyBudgetFromStore(store *registry.Store) float64 {
	if store == nil {
		return 0
	}
	raw, err := store.GetEncryptedConfig(configKeyEnergyBudget)
	if err != nil || raw == "" {
		return 0
	}
	budget, err := strconv.ParseFloat(raw, 64)
	if err != nil || budget < 0 {
		return 0
	}
	return budget
}

// energyStartDayFromStore returns the billing cycle start day (1-28, default 1).
func energyStartDayFromStore(store *registry.Store) int {
	if store == nil {
		return 1
	}
	raw, err := store.GetEncryptedConfig(configKeyEnergyStartDay)
	if err != nil || raw == "" {
		return 1
	}
	day, err := strconv.Atoi(raw)
	if err != nil || day < 1 || day > 28 {
		return 1
	}
	return day
}

// dayNumber maps a calendar date to a day index, avoiding DST skew.
func dayNumber(t time.Time) int64 {
	u := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
	return u.Unix() / 86400
}

// buildEnergyPeriod computes the current billing period's consumption, cost,
// month-end forecast, budget status, solar self-consumption and today's top
// consumer from the hub's daily energy rollups.
func buildEnergyPeriod(store *registry.Store, reg *registry.Registry, now time.Time) energyOverviewPeriod {
	startDay := energyStartDayFromStore(store)
	budget := energyBudgetFromStore(store)
	hubPrice := energyPriceFromStore(store)

	year, month, day := now.Date()
	startMonth := month
	if day < startDay {
		startMonth = month - 1
	}
	start := time.Date(year, startMonth, startDay, 0, 0, 0, 0, now.Location())
	next := start.AddDate(0, 1, 0)
	lengthDays := int(dayNumber(next) - dayNumber(start))
	elapsed := int(dayNumber(now)-dayNumber(start)) + 1
	if elapsed < 1 {
		elapsed = 1
	}
	if elapsed > lengthDays {
		elapsed = lengthDays
	}
	remaining := lengthDays - elapsed
	startStr := start.Format("2006-01-02")
	endStr := next.AddDate(0, 0, -1).Format("2006-01-02")
	todayStr := now.Format("2006-01-02")

	type monthRef struct {
		year  int
		month time.Month
	}
	months := []monthRef{{start.Year(), start.Month()}}
	if start.Year() != now.Year() || start.Month() != now.Month() {
		months = append(months, monthRef{now.Year(), now.Month()})
	}

	devices := reg.GetAll()
	byID := make(map[string]*registry.Device, len(devices))
	periodKWh := make(map[string]float64)
	todayKWh := make(map[string]float64)
	dailyConsumption := make(map[string]float64)
	solarKWh := 0.0

	for _, dev := range devices {
		byID[dev.ID] = dev
		production := dev.EnergyRole() == registry.EnergyRoleProduction
		for _, mm := range months {
			rows, err := reg.GetDailyEnergy(dev.ID, mm.year, int(mm.month))
			if err != nil {
				continue
			}
			for _, row := range rows {
				dayStr := fmt.Sprintf("%04d-%02d-%02d", row.Year, row.Month, row.Day)
				if dayStr < startStr || dayStr > todayStr {
					continue
				}
				if production {
					solarKWh += row.KWh
					continue
				}
				periodKWh[dev.ID] += row.KWh
				if dayStr == todayStr {
					todayKWh[dev.ID] += row.KWh
				}
				dailyConsumption[dayStr] += row.KWh
			}
		}
	}

	totalKWh := 0.0
	totalCost := 0.0
	for id, kwh := range periodKWh {
		totalKWh += kwh
		price := deviceEnergyPrice(byID[id], hubPrice)
		if usablePrice(price) {
			totalCost += kwh * price
		}
	}
	totalCost = round2(totalCost)

	// Forecast from the average of the last seven completed days in the period.
	dates := make([]string, 0, len(dailyConsumption))
	for dayStr, kwh := range dailyConsumption {
		if dayStr != todayStr && kwh > 0 {
			dates = append(dates, dayStr)
		}
	}
	sort.Strings(dates)
	if len(dates) > 7 {
		dates = dates[len(dates)-7:]
	}
	avgDaily := 0.0
	if len(dates) > 0 {
		sum := 0.0
		for _, dayStr := range dates {
			sum += dailyConsumption[dayStr]
		}
		avgDaily = sum / float64(len(dates))
	} else if elapsed > 0 {
		avgDaily = totalKWh / float64(elapsed)
	}
	forecastKWh := totalKWh + avgDaily*float64(remaining)

	effectivePrice := hubPrice
	if totalKWh > 0 && totalCost > 0 {
		effectivePrice = totalCost / totalKWh
	}
	forecastCost := round2(forecastKWh * effectivePrice)

	budgetState := "no budget"
	budgetLeft := 0.0
	if budget > 0 {
		switch {
		case totalCost > budget:
			budgetState = "over"
		case forecastCost > budget:
			budgetState = "at risk"
		default:
			budgetState = "on track"
		}
		budgetLeft = round2(math.Max(0, budget-totalCost))
	}

	selfConsumption := 0
	if solarKWh > 0 {
		selfConsumption = int(math.Round(math.Min(totalKWh, solarKWh) / solarKWh * 100))
	}

	topID := ""
	topKWh := 0.0
	for id, kwh := range todayKWh {
		if kwh > topKWh {
			topID, topKWh = id, kwh
		}
	}
	topName := ""
	topCost := 0.0
	if topID != "" {
		dev := byID[topID]
		if dev != nil {
			topName = dev.Name
			if topName == "" {
				topName = dev.ID
			}
		}
		if price := deviceEnergyPrice(dev, hubPrice); usablePrice(price) {
			topCost = round2(topKWh * price)
		}
	}

	return energyOverviewPeriod{
		Start:           startStr,
		End:             endStr,
		ElapsedDays:     elapsed,
		LengthDays:      lengthDays,
		KWh:             round2(totalKWh),
		Cost:            totalCost,
		ForecastKWh:     round2(forecastKWh),
		ForecastCost:    forecastCost,
		Budget:          budget,
		BudgetState:     budgetState,
		BudgetLeft:      budgetLeft,
		SelfConsumption: selfConsumption,
		TopConsumer:     topName,
		TopConsumerKWh:  round2(topKWh),
		TopConsumerCost: topCost,
	}
}
