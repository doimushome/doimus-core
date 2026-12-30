package pushrelay

import (
	"time"

	"github.com/doimus/backend/internal/i18n"
)

// AlertCategory is a built-in, user-facing alert type.
//
// The hub owns this catalog so the app never hardcodes it: a category is simply
// a state key plus the value that makes it worth a notification. Subscribing to
// one compiles down to the same Rule the raw rule editor produces, which is why
// no new wire format is needed.
//
// Each category carries two renderings of the same fact, because the two places
// it appears have opposite needs: Label explains the alert to someone choosing
// what to subscribe to, Push states it to someone glancing at a banner. Keeping
// both here rather than in a second list is what stops them drifting apart.
type AlertCategory struct {
	Key   string `json:"key"`
	Value string `json:"value"`
	Label string `json:"label"`
	Push  string `json:"push"`
	// WhileHome marks a category that still notifies while somebody is home even
	// when the away-only filter is on — a doorbell, an opened door/window or a
	// door unlock is news whether the house is empty or not. It still respects
	// quiet hours; only life-safety keys bypass those.
	WhileHome bool `json:"while_home,omitempty"`
}

// BuiltinCategories is the curated set a user can toggle. Keys come from the
// well-known state keys in PLUGIN.md (§1.4-1.5), so they cover the device types
// that actually raise alerts.
//
// Push copy is one word wherever a word will do — the device name already says
// what and where, so the body only has to say what changed. Water leak, Smoke
// and Gas keep their extra characters on purpose: a life-safety alert earns
// precision over brevity.
var BuiltinCategories = []AlertCategory{
	{Key: "motion", Value: "true", Label: "Motion detected", Push: "Motion"},
	{Key: "contact", Value: "true", Label: "Door or window opened", Push: "Opened", WhileHome: true},
	{Key: "doorbell", Value: "true", Label: "Doorbell ringing", Push: "Doorbell", WhileHome: true},
	{Key: "leak", Value: "true", Label: "Water leak detected", Push: "Water leak"},
	{Key: "smoke", Value: "true", Label: "Smoke detected", Push: "Smoke"},
	{Key: "gas", Value: "true", Label: "Gas detected", Push: "Gas"},
	{Key: "alarm", Value: "true", Label: "Security alarm triggered", Push: "Alarm"},
	{Key: "battery_low", Value: "true", Label: "Low battery", Push: "Low battery"},
	{Key: "occupancy", Value: "true", Label: "Occupancy detected", Push: "Occupied"},
	{Key: "locked", Value: "false", Label: "Door unlocked", Push: "Unlocked", WhileHome: true},
}

// Preferences is the friendly notification model, hub-wide.
//
// An absent category is off, so a hub that has just enabled push stays quiet
// until the user opts in. Rules remain a separate, advanced escape hatch; the
// effective rule set is the enabled categories plus whatever rules exist.
type Preferences struct {
	MutedDevices []string        `json:"muted_devices"`
	Categories   map[string]bool `json:"categories"`

	// QuietHours silences notifications inside a daily time window. It applies
	// to every notification except the safety keys, which always fire.
	QuietHours QuietHours `json:"quiet_hours"`
	// AwayOnly suppresses notifications while somebody is home, using the BLE
	// presence sensors as the source of truth. Safety keys and while-home
	// alerts (doorbell, contact, locked) still fire.
	AwayOnly bool `json:"away_only"`

	// AutomationRunNotifications sends the automatic "automation ran" push when
	// an automation fires. Absent (nil) means on; an individual automation can
	// still opt out with its notify_on_run flag, and rules with their own
	// notify/report action never get the automatic run notification anyway.
	AutomationRunNotifications *bool `json:"automation_run_notifications,omitempty"`

	// Language is the app language code (e.g. "it") the hub renders its own
	// device alerts and alert-type labels in. Empty means English.
	Language string `json:"language,omitempty"`
}

// AutomationRunNotificationsEnabled reports whether automatic run notifications
// are on for this hub. An absent value defaults to true.
func (p Preferences) AutomationRunNotificationsEnabled() bool {
	if p.AutomationRunNotifications == nil {
		return true
	}
	return *p.AutomationRunNotifications
}

// QuietHours is a daily window during which notifications are silenced, e.g.
// 20:00 → 07:00, in the hub's local timezone. The window may cross midnight
// (Start after End).
type QuietHours struct {
	Enabled bool   `json:"enabled"`
	Start   string `json:"start"`
	End     string `json:"end"`
}

// safetyKeys are never silenced: a leak, smoke or gas alert matters regardless of
// the hour or whether somebody is home.
var safetyKeys = map[string]bool{"leak": true, "smoke": true, "gas": true, "alarm": true}

// isSafetyKey reports whether a state key belongs to a life-safety alert.
func isSafetyKey(key string) bool { return safetyKeys[key] }

// isWhileHomeKey reports whether a state key belongs to an alert that still
// fires while somebody is home. Derived from BuiltinCategories so the catalog
// (and the app it is served to) stays the single source of truth.
func isWhileHomeKey(key string) bool {
	for _, category := range BuiltinCategories {
		if category.Key == key && category.WhileHome {
			return true
		}
	}
	return false
}

// Validate checks the user-editable fields and returns a message on the first
// problem, or "" when the preferences are usable. Kept here so the API can
// reject a bad window before it is persisted and silently never fires.
func (p Preferences) Validate() string {
	if !p.QuietHours.Enabled {
		return ""
	}
	if _, err := time.Parse("15:04", p.QuietHours.Start); err != nil {
		return "quiet_hours.start must be HH:MM"
	}
	if _, err := time.Parse("15:04", p.QuietHours.End); err != nil {
		return "quiet_hours.end must be HH:MM"
	}
	if p.QuietHours.Start == p.QuietHours.End {
		return "quiet_hours.start and end must differ"
	}
	return ""
}

// InQuietHours reports whether at falls inside the window. It is a pure
// predicate over an explicit instant so it is testable without a fake clock.
func (qh QuietHours) InQuietHours(at time.Time) bool {
	if !qh.Enabled {
		return false
	}

	local := at.Local()

	start, err := time.Parse("15:04", qh.Start)
	if err != nil {
		return false
	}
	end, err := time.Parse("15:04", qh.End)
	if err != nil {
		return false
	}

	now := local.Hour()*60 + local.Minute()
	startMin := start.Hour()*60 + start.Minute()
	endMin := end.Hour()*60 + end.Minute()

	// A window that does not cross midnight is a plain interval; one that does
	// (20:00 → 07:00) wraps, so the membership test inverts.
	if startMin <= endMin {
		return now >= startMin && now < endMin
	}
	return now >= startMin || now < endMin
}

// IsMuted reports whether a device is silenced. Mutes win over both category and
// custom rules, so switching a device off is always the last word.
func (p Preferences) IsMuted(deviceID string) bool {
	for _, id := range p.MutedDevices {
		if id == deviceID {
			return true
		}
	}
	return false
}

// categoryPush returns the terse copy for a rule that came from a category, or ""
// for a custom rule.
func categoryPush(key, value string) string {
	return localizedCategoryPush(key, value, "en")
}

// categoryMessages returns the localized label and push copy for a built-in
// category key, or empty strings when the key is not a built-in.
func categoryMessages(key, lang string) (label, push string) {
	m := i18n.For(lang)
	switch key {
	case "motion":
		return m.CatMotionLabel, m.CatMotionPush
	case "contact":
		return m.CatContactLabel, m.CatContactPush
	case "doorbell":
		return m.CatDoorbellLabel, m.CatDoorbellPush
	case "leak":
		return m.CatLeakLabel, m.CatLeakPush
	case "smoke":
		return m.CatSmokeLabel, m.CatSmokePush
	case "gas":
		return m.CatGasLabel, m.CatGasPush
	case "alarm":
		return m.CatAlarmLabel, m.CatAlarmPush
	case "battery_low":
		return m.CatBatteryLabel, m.CatBatteryPush
	case "occupancy":
		return m.CatOccupancyLabel, m.CatOccupancyPush
	case "locked":
		return m.CatUnlockedLabel, m.CatUnlockedPush
	}
	return "", ""
}

// localizedCategoryPush returns the matching built-in category's push copy in
// lang, falling back to its English copy.
func localizedCategoryPush(key, value, lang string) string {
	for _, category := range BuiltinCategories {
		if category.Key == key && category.Value == value {
			if _, push := categoryMessages(key, lang); push != "" {
				return push
			}
			return category.Push
		}
	}
	return ""
}

// localizeCategories returns a copy of the built-in catalog with labels and
// push copy in lang.
func localizeCategories(lang string) []AlertCategory {
	out := make([]AlertCategory, len(BuiltinCategories))
	copy(out, BuiltinCategories)
	for i := range out {
		if label, push := categoryMessages(out[i].Key, lang); push != "" {
			out[i].Label = label
			out[i].Push = push
		}
	}
	return out
}
