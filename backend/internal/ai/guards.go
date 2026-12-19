package ai

import (
	"fmt"
	"strings"
)

// Validate checks whether a command passes the full security policy.
// This is ported verbatim from the earlier assistant plugin's validateCommand(),
// preserving every check from the 14 test cases in that repo.
//
// Returns VettedCommand.Ok=false with a reason whenever the command would
// be unsafe or invalid according to the configured policy.
func Validate(cmd Command, cfg Config, registry Devices) VettedCommand {
	dev, exists := registry.Get(cmd.DeviceID)
	if !exists {
		return VettedCommand{Ok: false, Reason: "unknown device " + cmd.DeviceID}
	}

	devType := dev.Type
	if devType == "" {
		devType = "unknown"
	}

	// Safety-sensitive types gated behind user opt-in.
	if sensitivityTypes[devType] && !cfg.AllowSensitiveControl {
		return VettedCommand{
			Ok:     false,
			Reason: fmt.Sprintf("%s is a %s — enable 'Allow locks & heating' to let the assistant act on it", dev.Name, devType),
		}
	}

	// Unrecognized types blocked unless allowAllDevices.
	if !cfg.AllowAllDevices && !sensitivityTypes[devType] && !defaultControllableTypes[devType] {
		return VettedCommand{
			Ok:     false,
			Reason: fmt.Sprintf("%s is a %s, which the assistant does not control by default", dev.Name, devType),
		}
	}

	// Build declared capabilities lookup.
	declaredCaps := make(map[string]bool)
	for _, cap := range dev.Capabilities {
		declaredCaps[cap] = true
	}

	accepted := make(map[string]interface{})
	for key, value := range cmd.State {
		norm := normKey(key)

		// Read-only check: these describe rather than actuate. Writing them
		// would let a model fabricate sensor readings.
		if readOnlyCapabilities[norm] {
			return VettedCommand{Ok: false, Reason: fmt.Sprintf("%q is read-only and cannot be set on %s", key, dev.Name)}
		}

		// Self-command block: the assistant cannot command itself.
		if norm == "on" && devType == "ai_assistant" {
			return VettedCommand{Ok: false, Reason: "the assistant cannot command itself"}
		}

		// Must be a declared capability — the model invented it otherwise.
		if !declaredCaps[norm] {
			return VettedCommand{Ok: false, Reason: fmt.Sprintf("%s has no capability %q", dev.Name, key)}
		}

		// Primitive value check: no objects or arrays.
		if value == nil || isComplex(value) {
			return VettedCommand{Ok: false, Reason: fmt.Sprintf("value for %q must be a primitive", key)}
		}

		accepted[key] = value
	}

	if len(accepted) == 0 {
		return VettedCommand{Ok: false, Reason: "command contained no usable state"}
	}

	return VettedCommand{Ok: true, State: accepted}
}

func normKey(key string) string {
	var b strings.Builder
	b.Grow(len(key))
	for _, c := range strings.ToLower(key) {
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' {
			b.WriteRune(c)
		}
	}
	return b.String()
}

func isComplex(v interface{}) bool {
	switch v.(type) {
	case map[string]interface{}, map[interface{}]interface{}, []interface{}, []map[string]interface{}:
		return true
	}
	return false
}
