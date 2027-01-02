package registry

import "github.com/doimus/backend/internal/coerce"

const (
	CommodityElectricity = "electricity"
	CommodityGas         = "gas"
	CommodityWater       = "water"
)

// UsageCounterSpec maps a canonical plugin state key to its commodity and
// metric. Electricity keeps the legacy `energy` key and energy_* tables;
// these specs cover the new water/gas commodities.
type UsageCounterSpec struct {
	StateKey  string
	Commodity string
	Metric    string
}

var usageCounterSpecs = []UsageCounterSpec{
	{StateKey: "water_volume", Commodity: CommodityWater, Metric: "volume"},
	{StateKey: "gas_volume", Commodity: CommodityGas, Metric: "volume"},
	{StateKey: "gas_energy", Commodity: CommodityGas, Metric: "energy"},
}

var usageUnits = map[string]string{
	CommodityWater + "/volume":       "m³",
	CommodityGas + "/volume":         "m³",
	CommodityGas + "/energy":         "kWh",
	CommodityElectricity + "/energy": "kWh",
}

// UsageUnit returns the canonical display/storage unit for a commodity/metric.
func UsageUnit(commodity, metric string) string {
	return usageUnits[commodity+"/"+metric]
}

// UsageCommodityDefaults gives the canonical metric/unit for API callers that
// only name a commodity. Gas can also expose energy, but volume is the default
// because supplier bills and Gazpar/Fluvius readings are volume-based.
func UsageCommodityDefaults(commodity string) (metric, unit string, ok bool) {
	switch commodity {
	case CommodityWater:
		return "volume", UsageUnit(CommodityWater, "volume"), true
	case CommodityGas:
		return "volume", UsageUnit(CommodityGas, "volume"), true
	case CommodityElectricity:
		return "energy", UsageUnit(CommodityElectricity, "energy"), true
	default:
		return "", "", false
	}
}

// ValidUsageMetric reports whether a commodity/metric pair is stored by the
// commodity-aware usage pipeline.
func ValidUsageMetric(commodity, metric string) bool {
	_, ok := usageUnits[commodity+"/"+metric]
	return ok
}

// ExtractUsageCounters reads canonical cumulative utility registers from
// plugin state. Unknown keys remain plugin state but do not enter usage
// aggregation.
func ExtractUsageCounters(deviceID string, state map[string]any) []UsageCounter {
	if len(state) == 0 {
		return nil
	}
	out := make([]UsageCounter, 0, len(usageCounterSpecs))
	for _, spec := range usageCounterSpecs {
		value, ok := coerce.Float(state[spec.StateKey])
		if !ok {
			continue
		}
		out = append(out, UsageCounter{
			DeviceID:  deviceID,
			Commodity: spec.Commodity,
			Metric:    spec.Metric,
			Value:     value,
		})
	}
	return out
}
