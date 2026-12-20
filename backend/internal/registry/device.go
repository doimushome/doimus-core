package registry

import (
	"encoding/json"
	"time"
)

// DeviceType identifies the category of a smart home device.
type DeviceType string

const (
	TypeLight          DeviceType = "light"
	TypeSwitch         DeviceType = "switch"
	TypeSensor         DeviceType = "sensor"
	TypeLock           DeviceType = "lock"
	TypeThermostat     DeviceType = "thermostat"
	TypeAirConditioner DeviceType = "air_conditioner"
	TypeCamera         DeviceType = "camera"
	TypeDoorbell       DeviceType = "doorbell"
	TypeFan            DeviceType = "fan"
	TypeBlind          DeviceType = "blind"
	TypeOutlet         DeviceType = "outlet"
	TypeCarCharger     DeviceType = "car_charger"
	TypeMeter          DeviceType = "meter"
	TypeSpeaker        DeviceType = "speaker"
	TypeBridge         DeviceType = "bridge"
	TypeWaterHeater    DeviceType = "water_heater"
	TypeVacuum         DeviceType = "vacuum"
	TypeAlarmPanel     DeviceType = "alarm_panel"
	TypeAirPurifier    DeviceType = "air_purifier"
	TypeAirQuality     DeviceType = "air_quality"
	TypeHumidifier     DeviceType = "humidifier"
	TypeGarageDoor     DeviceType = "garage_door"
	TypeValve          DeviceType = "valve"
	TypeSiren          DeviceType = "siren"
	TypeAppliance      DeviceType = "appliance"
	TypePresenceSensor DeviceType = "presence_sensor"
	TypeWeatherStation DeviceType = "weather_station"
	TypeAIAssistant    DeviceType = "ai_assistant"
)

// AllDeviceTypes is the canonical vocabulary used by the docs and the app.
// Registration still accepts free-form strings: third-party plugins may invent
// types, and the app degrades unknown ones to sensor.
var AllDeviceTypes = []DeviceType{
	TypeLight, TypeSwitch, TypeSensor, TypeLock, TypeThermostat,
	TypeAirConditioner, TypeCamera, TypeDoorbell, TypeFan, TypeBlind,
	TypeOutlet, TypeCarCharger, TypeMeter, TypeSpeaker, TypeBridge,
	TypeWaterHeater, TypeVacuum, TypeAlarmPanel, TypeAirPurifier,
	TypeAirQuality, TypeHumidifier, TypeGarageDoor, TypeValve, TypeSiren,
	TypeAppliance, TypePresenceSensor, TypeWeatherStation, TypeAIAssistant,
}

// Device represents a single smart home device managed by Doimus.
//
// Capabilities define which state keys are valid for this device:
//
//	on           → bool
//	brightness   → int 0–100
//	color_temp   → int 2700–6500 (Kelvin)
//	hue          → int 0–360
//	saturation   → int 0–100
//	temperature  → float (°C)
//	humidity     → float 0–100
//	motion       → bool
//	contact      → bool (true = open)
//	locked       → bool
//	target_temp  → float (°C)
//	battery      → int 0–100
//	position     → int 0–100
type Device struct {
	ID           string         `json:"id"`
	Name         string         `json:"name"`
	Type         DeviceType     `json:"type"`
	Room         string         `json:"room"`
	PluginID     string         `json:"plugin_id"`
	State        map[string]any `json:"state"`
	Capabilities []string       `json:"capabilities"`
	Metadata     map[string]any `json:"metadata,omitempty"`
	Extra        map[string]any `json:"-"`
	CreatedAt    time.Time      `json:"created_at"`
	UpdatedAt    time.Time      `json:"updated_at"`
}

const (
	EnergyRoleConsumption = "consumption"
	EnergyRoleProduction  = "production"
)

// EnergyRole reports how the device's cumulative energy should be counted.
// Plugins declare metadata.energy_role = "production" for solar/battery
// production meters; everything else defaults to consumption.
func (d Device) EnergyRole() string {
	if d.Metadata != nil {
		for _, key := range []string{"energy_role", "role"} {
			if role, ok := d.Metadata[key].(string); ok {
				if role == EnergyRoleProduction || role == EnergyRoleConsumption {
					return role
				}
			}
		}
	}
	return EnergyRoleConsumption
}

// syncExtraAllowlist lists Extra keys safe to include in WebSocket sync events.
var syncExtraAllowlist = map[string]struct{}{
	"battery_level":    {},
	"firmware_version": {},
	"model":            {},
	"manufacturer":     {},
	"ip_address":       {},
	"mac_address":      {},
	"signal_strength":  {},
}

// toMap marshals the device to a generic map. The withExtra callback decides
// which Extra keys are included.
func (d Device) toMap(withExtra func(string) bool) map[string]any {
	out := map[string]any{
		"id":           d.ID,
		"name":         d.Name,
		"type":         d.Type,
		"room":         d.Room,
		"plugin_id":    d.PluginID,
		"state":        d.State,
		"capabilities": d.Capabilities,
		"created_at":   d.CreatedAt,
		"updated_at":   d.UpdatedAt,
	}
	if len(d.Metadata) > 0 {
		out["metadata"] = d.Metadata
	}
	for k, v := range d.Extra {
		if withExtra(k) {
			if _, exists := out[k]; !exists {
				out[k] = v
			}
		}
	}
	return out
}

// SyncJSON returns a JSON-safe map of the device with Extra fields filtered
// to only those in the allowlist. This prevents leaking vendor-specific
// metadata through WebSocket broadcasts (SEC-50).
func (d Device) SyncJSON() map[string]any {
	return d.toMap(func(k string) bool {
		_, ok := syncExtraAllowlist[k]
		return ok
	})
}

// MarshalJSON flattens Extra fields into the device payload so plugin-specific
// data remains visible to API clients.
func (d Device) MarshalJSON() ([]byte, error) {
	return json.Marshal(d.toMap(func(string) bool { return true }))
}

// UnmarshalJSON preserves unknown top-level fields in Extra so plugins can
// attach additional device data without losing it on round-trip.
func (d *Device) UnmarshalJSON(data []byte) error {
	type deviceJSON struct {
		ID           string         `json:"id"`
		Name         string         `json:"name"`
		Type         DeviceType     `json:"type"`
		Room         string         `json:"room"`
		PluginID     string         `json:"plugin_id"`
		State        map[string]any `json:"state"`
		Capabilities []string       `json:"capabilities"`
		Metadata     map[string]any `json:"metadata,omitempty"`
		CreatedAt    time.Time      `json:"created_at"`
		UpdatedAt    time.Time      `json:"updated_at"`
	}

	var alias deviceJSON
	if err := json.Unmarshal(data, &alias); err != nil {
		return err
	}

	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}

	*d = Device{
		ID:           alias.ID,
		Name:         alias.Name,
		Type:         alias.Type,
		Room:         alias.Room,
		PluginID:     alias.PluginID,
		State:        alias.State,
		Capabilities: alias.Capabilities,
		Metadata:     alias.Metadata,
		CreatedAt:    alias.CreatedAt,
		UpdatedAt:    alias.UpdatedAt,
	}

	known := map[string]struct{}{
		"id": {}, "name": {}, "type": {}, "room": {}, "plugin_id": {},
		"state": {}, "capabilities": {}, "metadata": {}, "created_at": {}, "updated_at": {},
	}
	for key, value := range raw {
		if _, ok := known[key]; ok {
			continue
		}
		if d.Extra == nil {
			d.Extra = make(map[string]any)
		}
		var decoded any
		if err := json.Unmarshal(value, &decoded); err != nil {
			continue
		}
		d.Extra[key] = decoded
	}

	return nil
}

// DeviceTimelineEventType identifies timeline event categories.
type DeviceTimelineEventType string

const (
	TimelineEventBoolChanged         DeviceTimelineEventType = "bool_changed"
	TimelineEventMajorTempChange     DeviceTimelineEventType = "major_temp_change"
	TimelineEventMajorHumidityChange DeviceTimelineEventType = "major_humidity_change"
	TimelineEventPositionChanged     DeviceTimelineEventType = "position_changed"
	TimelineEventTargetTempChanged   DeviceTimelineEventType = "target_temp_changed"
	TimelineEventBatteryLow          DeviceTimelineEventType = "battery_low_changed"
	TimelineEventPowerSpike          DeviceTimelineEventType = "power_spike"
	// TimelineEventValueChanged is used for plugin-declared activity keys
	// (metadata["activity"]) that are not covered by the built-in key handling.
	TimelineEventValueChanged DeviceTimelineEventType = "value_changed"
)

// DeviceTimelineEntry is a persisted state change event for a device.
type DeviceTimelineEntry struct {
	ID             int64                   `json:"id"`
	DeviceID       string                  `json:"device_id"`
	DeviceName     string                  `json:"device_name,omitempty"`
	StateKey       string                  `json:"state_key"`
	EventType      DeviceTimelineEventType `json:"event_type"`
	OldValue       string                  `json:"old_value"`
	NewValue       string                  `json:"new_value"`
	Delta          *float64                `json:"delta,omitempty"`
	ChangedAt      time.Time               `json:"changed_at"`
	ImageKey       string                  `json:"image_key,omitempty"`
	SourcePluginID string                  `json:"source_plugin_id,omitempty"`
}
