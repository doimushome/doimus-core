// Package permission owns the plugin permission allowlist and the mapping
// between the permission keys a plugin declares in the `doimus` block of its
// package.json and the permission objects the hub exposes over the API.
//
// Plugins declare bare keys ("voice"); API clients receive objects carrying the
// human-readable metadata they need to render a consent prompt. Keeping the
// mapping here means the sandbox (key-based enforcement) and the catalog share
// one definition.
package permission

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// Permission is the API representation of a capability a plugin declares.
// Field names mirror PluginPermission in the mobile app.
type Permission struct {
	Key          string `json:"key"`
	Label        string `json:"label"`
	Description  string `json:"description"`
	Required     bool   `json:"required"`
	OSPermission string `json:"os_permission,omitempty"`
}

// Catalog is the allowlist of permissions a plugin may declare. Unknown keys are
// rejected at install time so a plugin cannot request capabilities the hub does
// not explicitly support. OSPermission mirrors the Android manifest constants
// the mobile app already maps locally.
var Catalog = map[string]Permission{
	"voice": {
		Key:          "voice",
		Label:        "Microphone",
		Description:  "Record audio to answer voice commands.",
		OSPermission: "android.permission.RECORD_AUDIO",
	},
	"notifications": {
		Key:          "notifications",
		Label:        "Notifications",
		Description:  "Send alerts to your phone.",
		OSPermission: "android.permission.POST_NOTIFICATIONS",
	},
	"location": {
		Key:          "location",
		Label:        "Location",
		Description:  "Use your location for presence and local weather.",
		OSPermission: "android.permission.ACCESS_FINE_LOCATION",
	},
	"camera": {
		Key:          "camera",
		Label:        "Camera",
		Description:  "Stream camera images and store snapshots.",
		OSPermission: "android.permission.CAMERA",
	},
	"storage": {
		Key:         "storage",
		Label:       "Storage",
		Description: "Read and write files on the hub.",
	},
	"backup": {
		Key:         "backup",
		Label:       "Back up the hub",
		Description: "Create a backup archive of the hub and its settings.",
	},
	// Orchestration keys: see PLUGIN.md §1.3.1 for the read/write/virtual split.
	"devices:read": {
		Key:         "devices:read",
		Label:       "See other devices",
		Description: "Read the state of devices managed by other plugins.",
	},
	"devices:write": {
		Key:         "devices:write",
		Label:       "Control other devices",
		Description: "Send commands to devices managed by other plugins, such as lights and thermostats.",
	},
	"devices:virtual": {
		Key:         "devices:virtual",
		Label:       "Add computed devices",
		Description: "Publish devices it computes (no hardware) so the app and automations can use them.",
	},
}

// SortedKeys returns the allowlist keys in deterministic order, for error
// messages and docs.
func SortedKeys() []string {
	keys := make([]string, 0, len(Catalog))
	for k := range Catalog {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// Valid returns the subset of requested keys that are in the allowlist
// (deduplicated, order-preserving). Invalid keys are reported in the error.
// Empty input returns an empty slice and no error.
func Valid(requested []string) ([]string, error) {
	if len(requested) == 0 {
		return []string{}, nil
	}
	var valid, invalid []string
	seen := make(map[string]struct{}, len(requested))
	for _, key := range requested {
		key = strings.TrimSpace(key)
		if key == "" {
			continue
		}
		if _, ok := Catalog[key]; ok {
			if _, dup := seen[key]; !dup {
				seen[key] = struct{}{}
				valid = append(valid, key)
			}
		} else {
			invalid = append(invalid, key)
		}
	}
	if len(invalid) > 0 {
		return valid, fmt.Errorf("invalid permission(s): %q (valid: %s)",
			invalid, strings.Join(SortedKeys(), ", "))
	}
	return valid, nil
}

// Resolve maps permission keys to their metadata. Keys outside the allowlist are
// passed through with the key as the label rather than dropped, so unexpected
// data stays visible instead of disappearing silently. The result is never nil,
// so it always serializes as a JSON array rather than null.
func Resolve(keys []string) []Permission {
	out := make([]Permission, 0, len(keys))
	for _, key := range keys {
		key = strings.TrimSpace(key)
		if key == "" {
			continue
		}
		if p, ok := Catalog[key]; ok {
			out = append(out, p)
			continue
		}
		out = append(out, Permission{
			Key:         key,
			Label:       key,
			Description: "Unknown permission.",
		})
	}
	return out
}

// Keys extracts the keys from permission objects, deduplicated and
// order-preserving. The result is never nil so persisted values stay "[]"
// rather than becoming "null".
func Keys(perms []Permission) []string {
	out := make([]string, 0, len(perms))
	seen := make(map[string]struct{}, len(perms))
	for _, p := range perms {
		if p.Key == "" {
			continue
		}
		if _, dup := seen[p.Key]; dup {
			continue
		}
		seen[p.Key] = struct{}{}
		out = append(out, p.Key)
	}
	return out
}

// KeysFromJSON decodes a persisted permissions column. It accepts the current
// key-array format, permission objects, and the empty/null values older rows
// carry. Anything unparseable yields an empty slice.
func KeysFromJSON(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "null" {
		return []string{}
	}
	var keys []string
	if err := json.Unmarshal([]byte(raw), &keys); err == nil {
		return keys
	}
	var perms []Permission
	if err := json.Unmarshal([]byte(raw), &perms); err == nil {
		return Keys(perms)
	}
	return []string{}
}
