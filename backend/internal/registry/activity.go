package registry

// ActivitySpec is a plugin-declared description of which state keys should
// produce timeline activity entries and how. It is read from a device's
// metadata["activity"] at update time, so a plugin can opt its sensors into
// the activity timeline without the hub hardcoding every possible key.
type ActivitySpec struct {
	keys map[string]activityKeySpec
}

type activityKeySpec struct {
	Threshold *float64
}

// ParseActivitySpec reads an optional activity declaration from device metadata.
// Two forms are supported:
//
//	metadata: { "activity": { "pm25": { "threshold": 5 } } }
//	metadata: { "activity": ["pm25", "occupancy"] }
//
// The array form declares keys with default settings (threshold 0).
// Returns nil when absent or invalid, so existing behavior is unchanged.
func ParseActivitySpec(metadata map[string]any) *ActivitySpec {
	if len(metadata) == 0 {
		return nil
	}
	raw, ok := metadata["activity"]
	if !ok {
		return nil
	}

	spec := &ActivitySpec{keys: make(map[string]activityKeySpec)}

	switch t := raw.(type) {
	case map[string]any:
		for key, v := range t {
			if key == "" {
				continue
			}
			if ks, ok := v.(map[string]any); ok {
				var specKey activityKeySpec
				if th, ok := ks["threshold"].(float64); ok {
					specKey.Threshold = &th
				}
				spec.keys[key] = specKey
			} else if v == nil {
				spec.keys[key] = activityKeySpec{}
			}
		}
	case []any:
		for _, v := range t {
			if key, ok := v.(string); ok && key != "" {
				spec.keys[key] = activityKeySpec{}
			}
		}
	}

	if len(spec.keys) == 0 {
		return nil
	}
	return spec
}

// Declares reports whether key is opted into the activity timeline.
func (s *ActivitySpec) Declares(key string) bool {
	if s == nil {
		return false
	}
	_, ok := s.keys[key]
	return ok
}

// Threshold returns the minimum absolute delta for a numeric key. 0 means any change.
func (s *ActivitySpec) Threshold(key string) float64 {
	if s == nil {
		return 0
	}
	if ks, ok := s.keys[key]; ok && ks.Threshold != nil {
		return *ks.Threshold
	}
	return 0
}
