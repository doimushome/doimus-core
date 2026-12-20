package api

import (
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
	Type        string  `json:"type"`
	Role        string  `json:"role"`
	KWh         float64 `json:"kwh"`
	Cost        float64 `json:"cost"`
	PricePerKWh float64 `json:"price_per_kwh"`
	Share       float64 `json:"share"`
}

type energyOverviewDay struct {
	Day            int     `json:"day"`
	ConsumptionKWh float64 `json:"consumption_kwh"`
	ProductionKWh  float64 `json:"production_kwh"`
	Cost           float64 `json:"cost"`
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

type energyOverviewResponse struct {
	Year        int                    `json:"year"`
	Month       int                    `json:"month"`
	Currency    string                 `json:"currency"`
	PricePerKWh float64                `json:"price_per_kwh"`
	Totals      energyOverviewTotals   `json:"totals"`
	Devices     []energyOverviewDevice `json:"devices"`
	Daily       []energyOverviewDay    `json:"daily"`
	Hourly      []energyOverviewHour   `json:"hourly"`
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
		var dailyTotals []registry.DeviceDailyTotal
		if store != nil {
			currency, _ = store.GetEncryptedConfig(configKeyEnergyCurrency)
			if m, err := store.GetMonthlyTotals(year, month); err == nil {
				monthly = m
			} else if log != nil {
				log.Warn("energy overview: monthly totals", "error", err)
			}
			if d, err := store.GetDailyTotals(year, month); err == nil {
				dailyTotals = d
			} else if log != nil {
				log.Warn("energy overview: daily totals", "error", err)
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
				Type:        string(d.Type),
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

		type dayAccum struct {
			consumption float64
			production  float64
			cost        float64
		}
		dayMap := make(map[int]*dayAccum)
		for _, total := range dailyTotals {
			d := byID[total.DeviceID]
			if d == nil || total.KWh <= 0 {
				continue
			}
			a := dayMap[total.Day]
			if a == nil {
				a = &dayAccum{}
				dayMap[total.Day] = a
			}
			if d.EnergyRole() == registry.EnergyRoleProduction {
				a.production += total.KWh
			} else {
				a.consumption += total.KWh
				price := deviceEnergyPrice(d, hubPrice)
				if usablePrice(price) {
					a.cost += total.KWh * price
				}
			}
		}
		dayKeys := make([]int, 0, len(dayMap))
		for day := range dayMap {
			dayKeys = append(dayKeys, day)
		}
		sort.Ints(dayKeys)
		daily := make([]energyOverviewDay, 0, len(dayKeys))
		for _, day := range dayKeys {
			a := dayMap[day]
			daily = append(daily, energyOverviewDay{
				Day:            day,
				ConsumptionKWh: round2(a.consumption),
				ProductionKWh:  round2(a.production),
				Cost:           round2(a.cost),
			})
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
			Daily:       daily,
			Hourly:      hourly,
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
