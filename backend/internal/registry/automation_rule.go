package registry

import (
	"encoding/json"
	"time"
)

// When defines a condition that triggers a rule.
// It can be a leaf condition (type set) or a group of conditions (operator + conditions).
type When struct {
	// Operator is set when this When is a group of conditions.
	// "and" | "or". Empty means this is a leaf condition.
	Operator string `json:"operator,omitempty"`

	// Conditions is the list of child conditions for a group.
	// When non-empty, this When acts as a group and Operator must be set.
	Conditions []When `json:"conditions,omitempty"`

	Type string `json:"type"` // "time" | "device_state"

	// Time fields (when type == "time")
	Time string   `json:"time,omitempty"` // "HH:MM" format, e.g. "18:00"
	Days []string `json:"days,omitempty"` // optional: ["mon","tue","wed","thu","fri","sat","sun"], default=all days
	// Timezone is the IANA zone the Time is expressed in (e.g. "Europe/Rome").
	// Empty means the hub's local timezone.
	Timezone string `json:"timezone,omitempty"`

	OffsetMinutes int `json:"offset_minutes,omitempty"`

	// Device state fields (when type == "device_state")
	DeviceID string `json:"device_id,omitempty"`
	Key      string `json:"key,omitempty"`    // state key: "on", "motion", "contact", "temperature", etc.
	Change   string `json:"change,omitempty"` // "any" | "becomes" | "above" | "below"
	Value    any    `json:"value,omitempty"`  // required for becomes/above/below

	// DeviceType filters the trigger device by type when MatchMeta is set and DeviceID is empty.
	DeviceType string `json:"device_type,omitempty"`

	// MatchMeta filters which device_state changes trigger this rule.
	MatchMeta map[string]any `json:"match_meta,omitempty"`

	// ForMinutes requires this device_state trigger to stay continuously
	// satisfied for this many minutes before the rule fires. 0 fires at once.
	ForMinutes int `json:"for_minutes,omitempty"`
}

// IsGroup reports whether this When is a group of conditions.
func (w When) IsGroup() bool {
	return len(w.Conditions) > 0
}

// UnmarshalJSON implements custom unmarshaling for backward compatibility.
func (w *When) UnmarshalJSON(data []byte) error {
	var probe struct {
		Operator   string `json:"operator"`
		Conditions []When `json:"conditions"`
	}
	if err := json.Unmarshal(data, &probe); err == nil && len(probe.Conditions) > 0 {
		w.Operator = probe.Operator
		w.Conditions = probe.Conditions
		return nil
	}

	type leaf When
	var l leaf
	if err := json.Unmarshal(data, &l); err != nil {
		return err
	}
	*w = When(l)
	return nil
}

// MarshalJSON implements custom marshaling for backward compatibility.
func (w When) MarshalJSON() ([]byte, error) {
	if w.IsGroup() {
		type group struct {
			Operator   string `json:"operator"`
			Conditions []When `json:"conditions"`
		}
		return json.Marshal(group{Operator: w.Operator, Conditions: w.Conditions})
	}
	type leaf When
	return json.Marshal(leaf(w))
}

// ThenAction defines what to do when a rule fires.
type ThenAction struct {
	Type string `json:"type,omitempty"`

	DeviceIDs  []string       `json:"device_ids,omitempty"`
	DeviceType string         `json:"device_type,omitempty"`
	State      map[string]any `json:"state,omitempty"`

	MatchDeviceMeta map[string]any `json:"match_device_meta,omitempty"`

	Notify *NotifyAction      `json:"notify,omitempty"`
	Wait   *WaitAction        `json:"wait,omitempty"`
	Report *ReportStateAction `json:"report,omitempty"`
}

// ReportStateAction scans every device whose state[Key] equals Value.
type ReportStateAction struct {
	Key   string `json:"key"`
	Value any    `json:"value"`
	Title string `json:"title,omitempty"`
}

// NotifyAction delivers a push notification.
type NotifyAction struct {
	Title string `json:"title,omitempty"`
	Body  string `json:"body,omitempty"`
	// Actions are optional interactive buttons rendered on the notification.
	// Tapping one runs its State write on its DeviceIDs once, via a one-shot
	// token the hub mints when the rule fires.
	Actions []NotifyActionButton `json:"actions,omitempty"`
}

// NotifyActionButton is an interactive choice attached to a notify push.
// DeviceIDs and State define the set_device write it performs, matching the
// shape of a set_device action.
type NotifyActionButton struct {
	Title     string         `json:"title"`
	DeviceIDs []string       `json:"device_ids,omitempty"`
	State     map[string]any `json:"state,omitempty"`
}

// WaitAction pauses a rule for Seconds before running the next action.
type WaitAction struct {
	Seconds int `json:"seconds"`
}

// RuleMetadata tracks template and runtime info.
type RuleMetadata struct {
	Version      int    `json:"version"` // 3 for v3
	IsTemplate   bool   `json:"is_template,omitempty"`
	TemplateName string `json:"template_name,omitempty"`
}

// AutomationRule is a single automation stored in SQLite.
type AutomationRule struct {
	ID         string       `json:"id"`
	Name       string       `json:"name"`
	Enabled    bool         `json:"enabled"`
	When       When         `json:"when"`
	Conditions []When       `json:"conditions,omitempty"`
	Then       []ThenAction `json:"then"`
	// CooldownMinutes suppresses re-firing the rule for this many minutes
	// after an execution. 0 means no cooldown.
	CooldownMinutes int `json:"cooldown_minutes,omitempty"`
	// NotifyOnRun sends a push notification when this automation runs. Absent
	// (nil) means true, so notifications are on by default and only a rule
	// that explicitly sets false opts out. Rules that already carry a notify
	// or report_state action skip the automatic run notification to avoid
	// duplicate pushes.
	NotifyOnRun *bool        `json:"notify_on_run,omitempty"`
	Metadata    RuleMetadata `json:"metadata"`
	CreatedAt   time.Time    `json:"created_at"`
}

// NotifyOnRunEnabled reports whether the automatic run notification is on for
// this rule. An absent value defaults to true.
func (r *AutomationRule) NotifyOnRunEnabled() bool {
	if r == nil || r.NotifyOnRun == nil {
		return true
	}
	return *r.NotifyOnRun
}

// RuleReferencesDevice reports whether a rule references the given device ID.
func RuleReferencesDevice(rule *AutomationRule, deviceID string) bool {
	if rule == nil {
		return false
	}
	if WhenReferencesDevice(&rule.When, deviceID) {
		return true
	}
	for i := range rule.Conditions {
		if WhenReferencesDevice(&rule.Conditions[i], deviceID) {
			return true
		}
	}
	for _, action := range rule.Then {
		for _, id := range action.DeviceIDs {
			if id == deviceID {
				return true
			}
		}
	}
	return false
}

// WalkWhen visits every leaf of the When tree in depth-first order, invoking fn
// with a pointer to each leaf. Traversal stops early when fn returns true, and
// WalkWhen reports whether it stopped early.
func WalkWhen(w *When, fn func(*When) bool) bool {
	if w == nil || fn == nil {
		return false
	}
	if w.IsGroup() {
		for i := range w.Conditions {
			if WalkWhen(&w.Conditions[i], fn) {
				return true
			}
		}
		return false
	}
	return fn(w)
}

// WhenReferencesDevice reports whether a When (or any of its children) references the device ID.
func WhenReferencesDevice(w *When, deviceID string) bool {
	if w == nil {
		return false
	}
	found := false
	WalkWhen(w, func(leaf *When) bool {
		if leaf.Type == "device_state" && leaf.DeviceID == deviceID {
			found = true
			return true
		}
		return false
	})
	return found
}
