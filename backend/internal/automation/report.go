package automation

import (
	"fmt"
	"sort"
	"strings"

	"github.com/doimus/backend/internal/coerce"
)

// maxReportBodyChars bounds the generated push body. The relay hard-truncates a
// body at 1000 characters (the relay's MAX_BODY_LENGTH),
// which would cut the last device name mid-word, so the hub truncates first and
// says how many were left out.
const maxReportBodyChars = 900

// executeReportState sends one push naming every device whose state[Key] equals
// Value. Nothing is sent when no device matches, so a nightly rule stays silent
// on a quiet night.
func (e *Engine) executeReportState(rule *AutomationRule, actionIndex int, action ThenAction) error {
	if action.Report == nil {
		e.log.Warn("automation report_state skipped: no report payload",
			"id", rule.ID, "name", rule.Name)
		return nil
	}

	e.mu.RLock()
	notifier := e.notifier
	e.mu.RUnlock()

	// Scan first so the "nothing matched" case needs no notifier at all.
	names := e.devicesMatching(action.Report.Key, action.Report.Value)
	e.log.Info("automation report_state scanned",
		"id", rule.ID,
		"name", rule.Name,
		"key", action.Report.Key,
		"matched", len(names))
	if len(names) == 0 {
		return nil
	}

	if notifier == nil {
		e.log.Warn("automation report skipped: no notifier configured",
			"id", rule.ID, "name", rule.Name)
		return nil
	}

	title := rule.Name
	if action.Report.Title != "" {
		title = action.Report.Title
	}
	notifier(Notification{Title: title, Body: reportBody(names)})
	return nil
}

// devicesMatching returns the names of every device whose state[key] equals
// value, sorted by name. The registry iterates a map, so the order would
// otherwise differ on every run and the same night would read differently each
// time.
func (e *Engine) devicesMatching(key string, value any) []string {
	devices := e.registry.GetAll()
	names := make([]string, 0, len(devices))
	for _, d := range devices {
		actual, ok := d.State[key]
		if !ok {
			continue
		}
		if valuesLooseEqual(actual, value) {
			names = append(names, d.Name)
		}
	}
	sort.Strings(names)
	return names
}

// reportBody joins matching device names, trimming to maxReportBodyChars and
// appending the number of names dropped so a truncated report never looks
// complete. It keeps as many names as fit — including the "+N more" suffix in
// the budget — so the result can never exceed the cap.
func reportBody(names []string) string {
	if len(names) == 0 {
		return ""
	}
	// Take as many names as fit, suffix included. The list of matching devices is
	// small enough that the linear scan is not worth avoiding.
	for included := len(names); included >= 1; included-- {
		suffix := ""
		if omitted := len(names) - included; omitted > 0 {
			suffix = fmt.Sprintf(" +%d more", omitted)
		}
		var b strings.Builder
		for i := 0; i < included; i++ {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(names[i])
		}
		if b.Len()+len(suffix) <= maxReportBodyChars {
			return b.String() + suffix
		}
	}
	// A single name too long to ever fit: report it on its own rather than
	// dropping it, since a silent omission would look like a closed device.
	return names[0]
}

// valuesLooseEqual compares two values like valuesEqual, additionally treating a
// bool and its numeric equivalent as equal. Plugins disagree on the shape of a
// boolean state — doimus-ble-presence reports occupancy as 1/0 while most others
// report true/false — and no bool↔number coercion exists in the hub, so a plain
// valuesEqual would silently miss a device.
//
// A nil on either side never matches: a device that has not reported the key at
// all must not be counted as, say, "closed". Deliberately local: the same need
// shows up in pushrelay.presenceState, but bridging those two packages is not
// worth it for a handful of lines.
func valuesLooseEqual(a, b any) bool {
	if a == nil || b == nil {
		return false
	}
	if coerce.Equal(a, b) {
		return true
	}
	// Only bridge the shapes when both sides are a bool or a number; otherwise a
	// string or an object would collapse onto a bool.
	av, aok := boolEquivalent(a)
	bv, bok := boolEquivalent(b)
	return aok && bok && av == bv
}

// boolEquivalent maps a bool to 1/0 and a number to itself, so a boolean state
// and its numeric counterpart land on the same value while any other number (a
// 2, a 50) stays distinct instead of collapsing onto true. The bool reports
// whether v was one of those shapes.
func boolEquivalent(v any) (int64, bool) {
	if b, ok := v.(bool); ok {
		if b {
			return 1, true
		}
		return 0, true
	}
	if f, ok := coerce.Float(v); ok {
		return int64(f), true
	}
	return 0, false
}