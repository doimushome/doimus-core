package registry

import (
	"fmt"
	"regexp"
	"strings"
)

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

// secretKeyPattern matches leaf key names that conventionally hold a
// credential. It is only a fallback for keys the schema does not declare: a
// plugin whose schema dropped a secret field (e.g. after moving to a sign-in
// flow) can still carry the old value in its stored config, and that value must
// not leave the hub in cleartext.
var secretKeyPattern = regexp.MustCompile(`(?i)(passwords?|passphrases?|secrets?|tokens?|api[-_]?keys?|access[-_]?keys?|private[-_]?keys?|user[-_]?codes?|credentials?|pin)$`)

// RedactSecrets returns a copy of a config with every secret field replaced by
// SecretSentinel. The input map is never mutated.
func (s *ConfigSchema) RedactSecrets(config map[string]any) map[string]any {
	if config == nil {
		return nil
	}
	// Even without a schema (or for keys the schema does not declare), the
	// key-name fallback in redactValue still redacts credential-shaped values.
	redacted, _ := s.redactValue("", config).(map[string]any)
	return redacted
}

func (s *ConfigSchema) redactValue(path string, value any) any {
	if path != "" {
		field := s.Field(path)
		if (field != nil && field.Secret()) || (field == nil && secretLeafKey(path)) {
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

// secretLeafKey reports whether the final segment of a config path names a
// credential (e.g. "password", "cameras[0].accessToken").
func secretLeafKey(path string) bool {
	leaf := path
	if i := strings.LastIndexAny(leaf, ".["); i >= 0 {
		leaf = leaf[i+1:]
	}
	return secretKeyPattern.MatchString(strings.TrimSuffix(leaf, "]"))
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
