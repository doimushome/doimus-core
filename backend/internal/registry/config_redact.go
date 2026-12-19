package registry

import "fmt"

// SecretSentinel is the placeholder the hub substitutes for a secret value
// (a field the schema declares with `format: "password"` or `type: "secret"`)
// before a config is sent to a client.
//
// The client renders it as "saved — leave blank to keep" and sends it back
// unchanged when the user does not edit the field, so secrets never have to
// travel back to the app to be preserved.
const SecretSentinel = "__DOIMUS_KEEP__"

// IsSecretSentinel reports whether a value is the placeholder above.
func IsSecretSentinel(value any) bool {
	s, ok := value.(string)
	return ok && s == SecretSentinel
}

// RedactSecrets returns a copy of a config with every secret field replaced by
// SecretSentinel. The input map is never mutated.
func (s *ConfigSchema) RedactSecrets(config map[string]any) map[string]any {
	if config == nil {
		return nil
	}
	if s == nil {
		// Without a schema we cannot tell secrets from ordinary settings; return
		// the config untouched rather than pretend it is safe.
		return copyMap(config)
	}
	redacted, _ := s.redactValue("", config).(map[string]any)
	return redacted
}

func (s *ConfigSchema) redactValue(path string, value any) any {
	if path != "" {
		if field := s.Field(path); field != nil && field.Secret() {
			return SecretSentinel
		}
	}
	switch v := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, child := range v {
			out[key] = s.redactValue(joinPath(path, key), child)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, child := range v {
			out[i] = s.redactValue(fmt.Sprintf("%s[%d]", path, i), child)
		}
		return out
	}
	return value
}

// RestoreConfigSecrets puts the stored value back wherever the submitted config
// carries the sentinel, so a save that did not touch a secret keeps the real
// one. It needs no schema: the sentinel is only ever produced by the hub.
//
// A sentinel with nothing stored behind it (a stale form, a rotated config) is
// dropped rather than persisted as a literal placeholder.
func RestoreConfigSecrets(stored, submitted map[string]any) map[string]any {
	if submitted == nil {
		return nil
	}
	restored, ok := restoreValue(stored, submitted).(map[string]any)
	if !ok {
		return copyMap(submitted)
	}
	return restored
}

func restoreValue(stored, submitted any) any {
	if IsSecretSentinel(submitted) {
		return stored
	}
	switch v := submitted.(type) {
	case map[string]any:
		storedMap, _ := stored.(map[string]any)
		out := make(map[string]any, len(v))
		for key, child := range v {
			var previous any
			if storedMap != nil {
				previous = storedMap[key]
			}
			if IsSecretSentinel(child) {
				if previous != nil {
					out[key] = previous
				}
				continue
			}
			out[key] = restoreValue(previous, child)
		}
		return out
	case []any:
		storedList, _ := stored.([]any)
		out := make([]any, len(v))
		for i, child := range v {
			var previous any
			if i < len(storedList) {
				previous = storedList[i]
			}
			if IsSecretSentinel(child) {
				if previous != nil {
					out[i] = previous
				}
				continue
			}
			out[i] = restoreValue(previous, child)
		}
		return out
	}
	return submitted
}

func joinPath(parent, key string) string {
	if parent == "" {
		return key
	}
	return parent + "." + key
}

