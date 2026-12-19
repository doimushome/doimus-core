// Package ai provides Needle 3-based natural language control for smart home devices.
// It replaces the earlier cloud-LLM assistant plugin with a fully offline engine.
//
// Architecture: user text → Needle tool-calling → confidence gate → guard validation → device command.
package ai

// Message represents one turn in the conversation history passed as context.
type Message struct {
	Role    string // "user" | "assistant"
	Content string
}

// Intent is what Needle returns — proposed actions extracted from natural language.
type Intent struct {
	FunctionCalls   []FunctionCall
	SuppressedCalls []FunctionCall
	Confidence      float64
	Reasoning       string
}

// FunctionCall maps to one device capability action proposed by Needle.
type FunctionCall struct {
	Name      string                 `json:"name"`
	Arguments map[string]interface{} `json:"arguments"`
}

// ExecutionResult is the final output after classification and guard validation.
type ExecutionResult struct {
	Commands   []FunctionCall
	Actions    []Command `json:"-"`
	Applied    bool      // commands were executed successfully
	Pending    bool      // low confidence — need user confirmation
	Confidence float64
	Response   string
	Error      string
	Refused    []string // why individual commands were rejected
}

// DeviceEntry is a snapshot of a registered device used for tool definition.
type DeviceEntry struct {
	ID           string
	Name         string
	Type         string
	Capabilities []string
	State        map[string]interface{}
}

// Devices is the registry lookup interface.
type Devices interface {
	Get(id string) (*DeviceEntry, bool)
	List() []*DeviceEntry
}

// Command is the internal representation the hub understands when applying state changes.
type Command struct {
	DeviceID string
	State    map[string]interface{}
}

// VettedCommand is the outcome of running a command through guard validation.
type VettedCommand struct {
	Ok     bool
	Reason string
	State  map[string]interface{}
}

// Config mirrors the security policy toggles from the original plugin.
type Config struct {
	AllowSensitiveControl bool // lock, heater, valve, alarm, doorbell, garage
	AllowAllDevices       bool // allow any device type beyond defaults
}

// LogFn is how the engine logs to the hub.
type LogFn func(msg string, args ...any)

const maxMessages = 20

var (
	// readOnlyCapabilities are sensor keys that describe rather than actuate.
	readOnlyCapabilities = map[string]bool{
		"battery": true, "battery_low": true, "humidity": true,
		"temperature": true, "rssi": true, "occupancy": true,
		"people_home": true, "motion": true, "contact": true,
		"illuminance": true, "co2": true, "pm25": true,
		"online": true, "state": true, "last_seen": true,
		"signal": true,
	}

	// sensitivityTypes require explicit user opt-in. Every entry is a real
	// registry device type (registry.AllDeviceTypes) — pinned by
	// TestGuardTypeTablesOnlyUseRegistryTypes, which is how the dead "alarm",
	// "garage" and "heater" spellings came to be removed.
	sensitivityTypes = map[string]bool{
		"lock": true, "doorbell": true, "thermostat": true,
		"air_conditioner": true, "valve": true,
		"water_heater": true, "alarm_panel": true, "siren": true,
		"garage_door": true, "vacuum": true,
	}

	// defaultControllableTypes are allowed without opt-in.
	defaultControllableTypes = map[string]bool{
		"light": true, "switch": true, "outlet": true,
		"blind": true, "fan": true,
		"car_charger":  true,
		"air_purifier": true, "air_quality": true, "humidifier": true,
		"appliance": true, "presence_sensor": true, "weather_station": true,
		"ai_assistant": true,
	}
)
