package pushrelay

import (
	"time"

	"github.com/doimus/backend/internal/coerce"
)

// CooldownSpec is a plugin-declared notification cooldown, read from a device's
// metadata["notification_cooldown"].
//
// A plugin that produces a noisy signal — a battery camera whose motion flag
// comes from reachability rather than from a real event — declares how long the
// hub must wait before alerting about it again. The cooldown applies to the
// notification only: the state change still reaches the app, so the device
// keeps its motion state and its activity history.
//
// Two forms are supported:
//
//	metadata: { "notification_cooldown": { "motion": 300000 } }
//	metadata: { "notification_cooldown": { "motion": { "cooldown_ms": 300000 } } }
//
// The window is in milliseconds, the same unit the plugin config uses.
type CooldownSpec struct {
	windows map[string]time.Duration
}

// ParseCooldownSpec reads an optional cooldown declaration from device metadata.
// Returns nil when absent or unusable, so a device that declares nothing
// notifies on every change, exactly as before.
func ParseCooldownSpec(metadata map[string]any) *CooldownSpec {
	if len(metadata) == 0 {
		return nil
	}
	raw, ok := metadata["notification_cooldown"]
	if !ok {
		return nil
	}
	declared, ok := raw.(map[string]any)
	if !ok {
		return nil
	}

	windows := make(map[string]time.Duration, len(declared))
	for key, value := range declared {
		if key == "" {
			continue
		}
		if window, ok := cooldownWindowValue(value); ok {
			windows[key] = window
		}
	}
	if len(windows) == 0 {
		return nil
	}
	return &CooldownSpec{windows: windows}
}

// cooldownWindowValue reads one declared window, accepting both the bare
// millisecond count and the object form with an explicit "cooldown_ms".
func cooldownWindowValue(value any) (time.Duration, bool) {
	switch v := value.(type) {
	case map[string]any:
		ms, ok := coerce.Float(v["cooldown_ms"])
		if !ok {
			return 0, false
		}
		return durationFromMillis(ms)
	default:
		ms, ok := coerce.Float(value)
		if !ok {
			return 0, false
		}
		return durationFromMillis(ms)
	}
}

func durationFromMillis(ms float64) (time.Duration, bool) {
	if ms <= 0 {
		return 0, false
	}
	return time.Duration(ms) * time.Millisecond, true
}

// Window returns the cooldown declared for a state key. 0 means no cooldown,
// so a caller can use it directly as a "is there a window" answer.
func (s *CooldownSpec) Window(key string) time.Duration {
	if s == nil {
		return 0
	}
	return s.windows[key]
}
