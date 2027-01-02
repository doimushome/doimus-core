// Package capability owns the hub's shared vocabulary of device capability
// keys: what type a key's value has, its unit, whether it is writable, and a
// human label. Plugins may still invent keys — unknown keys are allowed — but
// the known core vocabulary is validated on writes and automation saves and is
// served to clients so the app and automations share one definition.
package capability

import (
	"encoding/json"
	"fmt"
	"sort"
)

// Definition describes one well-known device capability key.
type Definition struct {
	Key      string   `json:"key"`
	Label    string   `json:"label"`
	Type     string   `json:"type"` // boolean | number | string
	Unit     string   `json:"unit,omitempty"`
	Min      *float64 `json:"min,omitempty"`
	Max      *float64 `json:"max,omitempty"`
	Writable bool     `json:"writable"`
}

func f64(v float64) *float64 { return &v }

// catalog is the hub's core capability vocabulary. Ranges are advisory
// metadata (device classes differ — e.g. water-heater and AC target
// temperatures); type is enforced.
var catalog = map[string]Definition{
	"on":            {Key: "on", Label: "Power", Type: "boolean", Writable: true},
	"brightness":    {Key: "brightness", Label: "Brightness", Type: "number", Unit: "%", Min: f64(0), Max: f64(100), Writable: true},
	"color_temp":    {Key: "color_temp", Label: "Color temperature", Type: "number", Unit: "K", Min: f64(1500), Max: f64(6500), Writable: true},
	"color":         {Key: "color", Label: "Color", Type: "string", Writable: true},
	"effect":        {Key: "effect", Label: "Effect", Type: "string", Writable: true},
	"target_temp":   {Key: "target_temp", Label: "Target temperature", Type: "number", Unit: "°C", Writable: true},
	"temperature":   {Key: "temperature", Label: "Temperature", Type: "number", Unit: "°C"},
	"humidity":      {Key: "humidity", Label: "Humidity", Type: "number", Unit: "%"},
	"power":         {Key: "power", Label: "Power", Type: "number", Unit: "W"},
	"energy":        {Key: "energy", Label: "Energy", Type: "number", Unit: "kWh"},
	"water_volume":  {Key: "water_volume", Label: "Water volume", Type: "number", Unit: "m³"},
	"gas_volume":    {Key: "gas_volume", Label: "Gas volume", Type: "number", Unit: "m³"},
	"gas_energy":    {Key: "gas_energy", Label: "Gas energy", Type: "number", Unit: "kWh"},
	"current":       {Key: "current", Label: "Current", Type: "number", Unit: "A"},
	"voltage":       {Key: "voltage", Label: "Voltage", Type: "number", Unit: "V"},
	"battery":       {Key: "battery", Label: "Battery", Type: "number", Unit: "%", Min: f64(0), Max: f64(100)},
	"battery_low":   {Key: "battery_low", Label: "Battery low", Type: "boolean"},
	"position":      {Key: "position", Label: "Position", Type: "number", Unit: "%", Min: f64(0), Max: f64(100), Writable: true},
	"locked":        {Key: "locked", Label: "Locked", Type: "boolean", Writable: true},
	"charging":      {Key: "charging", Label: "Charging", Type: "boolean", Writable: true},
	"motion":        {Key: "motion", Label: "Motion", Type: "boolean"},
	"contact":       {Key: "contact", Label: "Contact", Type: "boolean"},
	"occupancy":     {Key: "occupancy", Label: "Occupancy", Type: "boolean"},
	"people_home":   {Key: "people_home", Label: "People home", Type: "number"},
	"illuminance":   {Key: "illuminance", Label: "Illuminance", Type: "number", Unit: "lx"},
	"rssi":          {Key: "rssi", Label: "Signal", Type: "number", Unit: "dBm"},
	"heating_state": {Key: "heating_state", Label: "Heating state", Type: "string", Writable: true},
	"mode":          {Key: "mode", Label: "Mode", Type: "string", Writable: true},
	"fan_speed":     {Key: "fan_speed", Label: "Fan speed", Type: "string", Writable: true},
	"swing":         {Key: "swing", Label: "Swing", Type: "string", Writable: true},
	"volume":        {Key: "volume", Label: "Volume", Type: "number", Unit: "%", Min: f64(0), Max: f64(100), Writable: true},
	"source":        {Key: "source", Label: "Source", Type: "string", Writable: true},
	"shuffle":       {Key: "shuffle", Label: "Shuffle", Type: "boolean", Writable: true},
	"repeat":        {Key: "repeat", Label: "Repeat", Type: "string", Writable: true},
}

// Lookup returns the definition for a known capability key.
func Lookup(key string) (Definition, bool) {
	d, ok := catalog[key]
	return d, ok
}

// All returns every known capability definition ordered by key.
func All() []Definition {
	out := make([]Definition, 0, len(catalog))
	for _, d := range catalog {
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

// Validate checks a value against a known capability's type. Unknown keys are
// accepted (plugins may define their own); ranges are advisory and not
// enforced here because they vary by device class.
func Validate(key string, value any) error {
	def, ok := catalog[key]
	if !ok {
		return nil
	}
	switch def.Type {
	case "boolean":
		if _, ok := value.(bool); !ok {
			return fmt.Errorf("%s must be a boolean", key)
		}
	case "number":
		if !isNumber(value) {
			return fmt.Errorf("%s must be a number", key)
		}
	case "string":
		if _, ok := value.(string); !ok {
			return fmt.Errorf("%s must be a string", key)
		}
	}
	return nil
}

func isNumber(v any) bool {
	switch v.(type) {
	case float64, float32, int, int8, int16, int32, int64,
		uint, uint8, uint16, uint32, uint64, json.Number:
		return true
	}
	return false
}
