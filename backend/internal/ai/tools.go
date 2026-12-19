package ai

import (
	"fmt"
	"sort"
	"strings"

	"github.com/doimus/backend/internal/coerce"
)

// ToolDef matches Needle's expected input shape. The set is fixed and tiny:
// one tool per action class with the device carried as an argument. Tool
// count never grows with the registry, so the static prefix stays far below
// the model context window no matter how many devices the hub owns.
type ToolDef struct {
	Name        string                 `json:"name"`
	Description string                 `json:"description"`
	Parameters  map[string]interface{} `json:"parameters"`
}

// powerKeys are the capability spellings that mean on/off on a device.
var powerKeys = []string{"on", "enabled", "power"}

// dedicatedCaps are handled by narrow tools; everything else controllable
// falls through to the generic set_extra tool.
var dedicatedCaps = map[string]bool{
	"on": true, "enabled": true, "power": true,
	"brightness": true, "position": true, "target_temp": true,
}

func deviceParam() map[string]interface{} {
	return map[string]interface{}{
		"type":        "string",
		"description": "Device name or ID exactly as shown in the known devices list.",
	}
}

// BuildToolSet returns the fixed generic tool set. The device list only feeds
// the set_extra capability enum; tool count stays at 4, or 5 when devices
// expose extra tunable settings beyond power/brightness/position/temperature.
func BuildToolSet(devices []*DeviceEntry) []ToolDef {
	tools := []ToolDef{
		{
			Name:        "set_power",
			Description: "Turn a named smart-home device on or off.",
			Parameters: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"device": deviceParam(),
					"action": map[string]interface{}{
						"type":        "string",
						"enum":        []string{"on", "off"},
						"description": "on or off as stated.",
					},
				},
				"required": []string{"device", "action"},
			},
		},
		{
			Name:        "set_brightness",
			Description: "Set brightness of a named light from 0 to 100.",
			Parameters: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"device": deviceParam(),
					"brightness": map[string]interface{}{
						"type":        "integer",
						"minimum":     0,
						"maximum":     100,
						"description": "Brightness from 0 to 100.",
					},
				},
				"required": []string{"device", "brightness"},
			},
		},
		{
			Name:        "set_position",
			Description: "Set blind or shutter position: 0 fully open, 100 fully closed.",
			Parameters: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"device": deviceParam(),
					"position": map[string]interface{}{
						"type":        "integer",
						"minimum":     0,
						"maximum":     100,
						"description": "Position 0 fully open to 100 fully closed.",
					},
				},
				"required": []string{"device", "position"},
			},
		},
		{
			Name:        "set_temperature",
			Description: "Set target temperature in Celsius on a thermostat or air conditioner.",
			Parameters: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"device": deviceParam(),
					"temperature": map[string]interface{}{
						"type":        "number",
						"minimum":     5,
						"maximum":     35,
						"description": "Target temperature in Celsius.",
					},
				},
				"required": []string{"device", "temperature"},
			},
		},
		{
			Name:        "get_state",
			Description: "Report the current readings of a named device or sensor, such as the weather, a temperature or a battery level. Use for questions, never for changing anything.",
			Parameters: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"device": deviceParam(),
				},
				"required": []string{"device"},
			},
		},
	}

	if extra := extraCapabilities(devices); len(extra) > 0 {
		enum := make([]string, len(extra))
		copy(enum, extra)
		tools = append(tools, ToolDef{
			Name:        "set_extra",
			Description: "Set any other named setting on a known device, such as fan speed or color temperature. Use only a capability listed for that device.",
			Parameters: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"device": deviceParam(),
					"capability": map[string]interface{}{
						"type":        "string",
						"enum":        enum,
						"description": "Which setting to change.",
					},
					"value": map[string]interface{}{
						"type":        "string",
						"description": "Verbatim value from the request, e.g. medium, 3000.",
					},
				},
				"required": []string{"device", "capability", "value"},
			},
		})
	}

	return tools
}

// dedupCaps returns the device's capabilities in declared spelling,
// deduplicated by normalized name.
func dedupCaps(dev *DeviceEntry) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, cap := range dev.Capabilities {
		norm := normKey(cap)
		if seen[norm] {
			continue
		}
		seen[norm] = true
		out = append(out, cap)
	}
	return out
}

// extraCapabilities collects the normalized controllable capabilities that
// have no dedicated tool, sorted for a deterministic schema.
func extraCapabilities(devices []*DeviceEntry) []string {
	set := map[string]bool{}
	for _, dev := range devices {
		for _, cap := range dedupCaps(dev) {
			norm := normKey(cap)
			if dedicatedCaps[norm] || readOnlyCapabilities[norm] {
				continue
			}
			set[norm] = true
		}
	}
	extra := make([]string, 0, len(set))
	for cap := range set {
		extra = append(extra, cap)
	}
	sort.Strings(extra)
	return extra
}

// readableCaps returns the device's reportable state keys in declared
// spelling: controllable capabilities plus sensor readings. Reported
// verbatim from stored state, never written.
func readableCaps(dev *DeviceEntry) []string {
	out := []string{}
	for _, cap := range dedupCaps(dev) {
		if norm := normKey(cap); norm == "state" || norm == "last_seen" || norm == "signal" {
			continue
		}
		out = append(out, cap)
	}
	return out
}

// controllableCaps returns the device's writable capabilities in declared
// spelling, deduplicated by normalized name.
func controllableCaps(dev *DeviceEntry) []string {
	out := []string{}
	for _, cap := range dedupCaps(dev) {
		if readOnlyCapabilities[normKey(cap)] {
			continue
		}
		out = append(out, cap)
	}
	return out
}

// deviceSummary renders the compact device list for the prompt context: one
// line per device with controllable capabilities, plus a readable section
// for sensors and other state the assistant may report but never write.
func deviceSummary(devices []*DeviceEntry) string {
	lines := make([]string, 0, len(devices))
	readable := make([]string, 0, len(devices))
	for _, dev := range devices {
		caps := controllableCaps(dev)
		if len(caps) > 0 {
			lines = append(lines, fmt.Sprintf("- %s | %s | %s | %s", dev.Name, dev.ID, dev.Type, strings.Join(caps, ", ")))
			continue
		}
		if caps := readableCaps(dev); len(caps) > 0 {
			readable = append(readable, fmt.Sprintf("- %s | %s | %s", dev.Name, dev.ID, strings.Join(caps, ", ")))
		}
	}
	if len(lines) == 0 && len(readable) == 0 {
		return "Known devices: none."
	}
	out := ""
	if len(lines) > 0 {
		out = "Known devices (name | id | type | controllable capabilities):\n" + strings.Join(lines, "\n")
	}
	if len(readable) > 0 {
		if out != "" {
			out += "\n"
		}
		out += "Readable sensors (name | id | reportable readings — use get_state, never set):\n" + strings.Join(readable, "\n")
	}
	return out
}

// deviceCapKey finds the device's declared spelling for one of the candidate
// capability names, or "" when the device declares none of them.
func deviceCapKey(dev *DeviceEntry, candidates ...string) string {
	for _, cap := range dev.Capabilities {
		for _, c := range candidates {
			if normKey(cap) == normKey(c) {
				return cap
			}
		}
	}
	return ""
}

// matchNorm folds a name or ID for comparison: case, underscores and hyphens
// are insignificant, so "living_room-lamp" matches "Living room lamp".
func matchNorm(s string) string {
	s = strings.ToLower(s)
	s = strings.ReplaceAll(s, "_", " ")
	s = strings.ReplaceAll(s, "-", " ")
	return strings.Join(strings.Fields(s), " ")
}

// resolveDevice maps the model's device string to a registry entry by exact
// ID, then case-insensitive ID or name, then normalized spelling. No
// substring guessing: an ambiguous mention resolves to nothing and the guard
// refuses it instead of driving the wrong device.
func resolveDevice(s string, devices []*DeviceEntry) *DeviceEntry {
	if s == "" {
		return nil
	}
	for _, d := range devices {
		if d.ID == s {
			return d
		}
	}
	lower := strings.ToLower(s)
	for _, d := range devices {
		if strings.ToLower(d.ID) == lower || strings.ToLower(d.Name) == lower {
			return d
		}
	}
	n := matchNorm(s)
	for _, d := range devices {
		if matchNorm(d.ID) == n || matchNorm(d.Name) == n {
			return d
		}
	}
	// The model shortens long IDs ("Daikin") or names a type ("light").
	// Accept either only when exactly one device matches.
	if len(n) < 3 {
		return nil
	}
	var match *DeviceEntry
	for _, d := range devices {
		name, id := matchNorm(d.Name), matchNorm(d.ID)
		partial := strings.HasPrefix(name, n) || strings.HasPrefix(id, n) ||
			strings.Contains(name, n) || strings.Contains(id, n)
		if !partial && matchNorm(d.Type) != n {
			continue
		}
		if match != nil {
			return nil
		}
		match = d
	}
	return match
}

func stringArg(v interface{}) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case bool:
		if t {
			return "true"
		}
		return "false"
	case float64:
		if t == float64(int64(t)) {
			return fmt.Sprintf("%d", int64(t))
		}
		return strings.TrimRight(strings.TrimRight(fmt.Sprintf("%f", t), "0"), ".")
	default:
		return fmt.Sprint(v)
	}
}

func toFloat(v interface{}) (float64, bool) {
	if f, ok := coerce.Float(v); ok {
		return f, true
	}
	if s, ok := v.(string); ok {
		var f float64
		if _, err := fmt.Sscanf(strings.TrimSpace(s), "%f", &f); err == nil {
			return f, true
		}
	}
	return 0, false
}

// coerceExtraValue converts the verbatim string from set_extra back to the
// type the device state holds, so numbers stay numbers and switches stay
// booleans instead of being stored as strings.
func coerceExtraValue(raw interface{}, dev *DeviceEntry, key string) interface{} {
	kind := stateKind(dev, key)
	if b, ok := raw.(bool); ok && kind == "boolean" {
		return b
	}
	if f, ok := raw.(float64); ok && kind == "number" {
		return f
	}
	s := stringArg(raw)
	switch kind {
	case "boolean":
		switch strings.ToLower(strings.TrimSpace(s)) {
		case "true", "on", "1":
			return true
		case "false", "off", "0":
			return false
		}
		return s
	case "number":
		if f, ok := toFloat(s); ok {
			return f
		}
		return s
	default:
		return s
	}
}

// stateKind infers the JSON type of a capability from the device's current
// state so set_extra values keep their native type.
func stateKind(dev *DeviceEntry, key string) string {
	if dev == nil {
		return "string"
	}
	switch normKey(key) {
	case "on", "enabled", "power":
		return "boolean"
	case "brightness", "position", "target_temp", "color_temp":
		return "number"
	}
	if dev.State != nil {
		if v, ok := dev.State[key]; ok {
			switch v.(type) {
			case bool:
				return "boolean"
			case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64:
				return "number"
			}
		}
		for stateKey, v := range dev.State {
			if normKey(stateKey) != normKey(key) {
				continue
			}
			switch v.(type) {
			case bool:
				return "boolean"
			case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64:
				return "number"
			}
		}
	}
	return "string"
}

// renderState answers a get_state call from stored device state: no writes,
// no guards. Weather renders as a sentence; everything else as a compact
// reading list drawn from the device's declared capabilities.
func renderState(fc FunctionCall, byID map[string]*DeviceEntry, devices []*DeviceEntry) (string, bool) {
	var dev *DeviceEntry
	for _, d := range byID {
		if d.ID == stringArg(fc.Arguments["device"]) {
			dev = d
			break
		}
	}
	if dev == nil {
		dev = resolveDevice(stringArg(fc.Arguments["device"]), devices)
	}
	if dev == nil {
		return "", false
	}
	if isWeatherDevice(dev) {
		return renderWeather(dev), true
	}
	parts := make([]string, 0, len(dev.Capabilities))
	for _, cap := range readableCaps(dev) {
		v, ok := stateValue(dev, cap)
		if !ok {
			continue
		}
		parts = append(parts, humanValue(v, cap))
	}
	if len(parts) == 0 {
		return fmt.Sprintf("%s has no readings right now.", dev.Name), true
	}
	return fmt.Sprintf("%s: %s.", dev.Name, strings.Join(parts, ", ")), true
}

func stateValue(dev *DeviceEntry, key string) (interface{}, bool) {
	if dev.State == nil {
		return nil, false
	}
	if v, ok := dev.State[key]; ok && v != nil {
		return v, true
	}
	for k, v := range dev.State {
		if normKey(k) == normKey(key) && v != nil {
			return v, true
		}
	}
	return nil, false
}

func isWeatherDevice(dev *DeviceEntry) bool {
	if dev.ID == "weather-core" || normKey(dev.Type) == "weather" {
		return true
	}
	_, hasTemp := stateValue(dev, "temperature")
	_, hasCond := stateValue(dev, "condition")
	_, hasHum := stateValue(dev, "humidity")
	return hasTemp && hasCond && hasHum
}

// renderWeather answers "what's the weather" from stored readings:
// "14.4°C, few clouds. Feels like 12.1°C, humidity 71%."
func renderWeather(dev *DeviceEntry) string {
	temp, _ := stateValue(dev, "temperature")
	cond, _ := stateValue(dev, "condition")
	feels, hasFeels := stateValue(dev, "feels_like")
	hum, hasHum := stateValue(dev, "humidity")
	head := fmt.Sprintf("%s, %s", humanValue(temp, "temperature"), humanValue(cond, "condition"))
	tail := []string{}
	if hasFeels {
		tail = append(tail, fmt.Sprintf("feels like %s", humanValue(feels, "feels_like")))
	}
	if hasHum {
		tail = append(tail, fmt.Sprintf("humidity %s", humanValue(hum, "humidity")))
	}
	if len(tail) == 0 {
		return head + "."
	}
	return head + ". " + strings.Join(tail, ", ") + "."
}

func humanValue(v interface{}, cap string) string {
	switch normKey(cap) {
	case "temperature", "feels_like", "dew_point":
		if f, ok := toFloat(v); ok {
			return fmt.Sprintf("%.1f°C", f)
		}
	case "humidity", "cloud_cover", "battery", "rain_chance":
		if f, ok := toFloat(v); ok {
			return fmt.Sprintf("%.0f%%", f)
		}
	case "pressure":
		if f, ok := toFloat(v); ok {
			return fmt.Sprintf("%.0f hPa", f)
		}
	case "wind_speed":
		if f, ok := toFloat(v); ok {
			return fmt.Sprintf("%.1f m/s", f)
		}
	}
	return strings.TrimSpace(fmt.Sprintf("%v", v))
}

func joinAnswers(answers []string) string {
	return strings.Join(answers, " ")
}

// translateToCmd maps a Needle FunctionCall into the hub's internal Command form.
func translateToCmd(fc FunctionCall, devices []*DeviceEntry) Command {
	dev := resolveDevice(stringArg(fc.Arguments["device"]), devices)

	if dev == nil {
		id := stringArg(fc.Arguments["device"])
		if id == "" {
			id = fc.Name
		}
		state := make(map[string]interface{})
		for key, value := range fc.Arguments {
			if key == "device" {
				continue
			}
			state[key] = value
		}
		return Command{DeviceID: id, State: state}
	}

	switch fc.Name {
	case "set_power":
		action := strings.ToLower(strings.TrimSpace(stringArg(fc.Arguments["action"])))
		var on bool
		switch action {
		case "on", "true", "1":
			on = true
		case "off", "false", "0":
			on = false
		default:
			return Command{DeviceID: dev.ID, State: map[string]interface{}{}}
		}
		key := deviceCapKey(dev, powerKeys...)
		if key == "" {
			key = "on"
		}
		return Command{DeviceID: dev.ID, State: map[string]interface{}{key: on}}
	case "set_brightness":
		key := deviceCapKey(dev, "brightness")
		if key == "" {
			key = "brightness"
		}
		if v, ok := toFloat(fc.Arguments["brightness"]); ok {
			return Command{DeviceID: dev.ID, State: map[string]interface{}{key: v}}
		}
		return Command{DeviceID: dev.ID, State: map[string]interface{}{}}
	case "set_position":
		key := deviceCapKey(dev, "position")
		if key == "" {
			key = "position"
		}
		if v, ok := toFloat(fc.Arguments["position"]); ok {
			return Command{DeviceID: dev.ID, State: map[string]interface{}{key: v}}
		}
		return Command{DeviceID: dev.ID, State: map[string]interface{}{}}
	case "set_temperature":
		key := deviceCapKey(dev, "target_temp")
		if key == "" {
			key = "target_temp"
		}
		if v, ok := toFloat(fc.Arguments["temperature"]); ok {
			return Command{DeviceID: dev.ID, State: map[string]interface{}{key: v}}
		}
		return Command{DeviceID: dev.ID, State: map[string]interface{}{}}
	case "set_extra":
		capName := stringArg(fc.Arguments["capability"])
		key := deviceCapKey(dev, capName)
		if key == "" {
			return Command{DeviceID: dev.ID, State: map[string]interface{}{capName: stringArg(fc.Arguments["value"])}}
		}
		return Command{DeviceID: dev.ID, State: map[string]interface{}{key: coerceExtraValue(fc.Arguments["value"], dev, key)}}
	default:
		// Only declared tools are executable. An invented call must not be
		// turned into a state write just because its arguments look plausible.
		return Command{DeviceID: dev.ID, State: map[string]interface{}{}}
	}
}

// formatResponse generates a brief confirmation message from executed commands.
func formatResponse(intent Intent) string {
	if intent.Reasoning != "" {
		return intent.Reasoning
	}

	if len(intent.FunctionCalls) == 1 {
		fc := intent.FunctionCalls[0]
		return fmt.Sprintf("Executed %s.", fc.Name)
	}

	if len(intent.FunctionCalls) > 1 {
		return fmt.Sprintf("Executed %d actions.", len(intent.FunctionCalls))
	}

	return "Done."
}

// formatConfirmation generates a confirmation prompt for low-confidence commands.
func formatConfirmation(intent Intent) string {
	actions := make([]string, 0, len(intent.FunctionCalls))
	for _, fc := range intent.FunctionCalls {
		args := describeArgs(fc)
		actions = append(actions, fmt.Sprintf("%s (%s)", fc.Name, args))
	}
	return fmt.Sprintf("I think you want to: %s. Confirm?", strings.Join(actions, "; "))
}

func describeArgs(fc FunctionCall) string {
	parts := make([]string, 0, len(fc.Arguments))
	for k, v := range fc.Arguments {
		parts = append(parts, fmt.Sprintf("%s=%v", k, v))
	}
	return strings.Join(parts, ", ")
}
