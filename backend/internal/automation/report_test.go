package automation

import (
	"fmt"
	"strings"
	"testing"

	"github.com/doimus/backend/internal/registry"
)

// seedContact saves a contact-sensor-shaped device.
func seedContact(t *testing.T, reg *registry.Registry, id, name string, open bool) {
	t.Helper()
	err := reg.Save(&registry.Device{
		ID:           id,
		Name:         name,
		Type:         registry.TypeSensor,
		PluginID:     "t",
		Capabilities: []string{"contact"},
		State:        map[string]any{"contact": open},
	})
	if err != nil {
		t.Fatalf("seed %s: %v", id, err)
	}
}

// TestEngine_ReportStateAction verifies the report scans the whole registry and
// names every device in the target state, in a stable order.
func TestEngine_ReportStateAction(t *testing.T) {
	eng, _, _, reg := newTestEngine(t)

	// Saved out of alphabetical order to prove the body is sorted: the registry
	// iterates a map, so unsorted output would differ on every run.
	seedContact(t, reg, "c1", "Zara window", true)
	seedContact(t, reg, "c2", "Bath window", true)
	seedContact(t, reg, "c3", "Front door", false)

	notified := make(chan [2]string, 1)
	eng.SetNotifier(func(n Notification) { notified <- [2]string{n.Title, n.Body} })

	rule := &AutomationRule{
		Name:    "Night Check",
		Enabled: true,
		When:    When{Type: "time", Time: "23:00"},
		Then: []ThenAction{
			{Type: "report_state", Report: &ReportStateAction{Key: "contact", Value: true}},
		},
	}
	if err := eng.Create(rule); err != nil {
		t.Fatalf("Create: %v", err)
	}

	if err := eng.executeThenAction(t.Context(), rule, 0, rule.Then[0], nil); err != nil {
		t.Fatalf("executeThenAction: %v", err)
	}

	select {
	case got := <-notified:
		// Title falls back to the rule name when the action sets none.
		if got[0] != "Night Check" {
			t.Errorf("title = %q, want the rule name", got[0])
		}
		if got[1] != "Bath window, Zara window" {
			t.Errorf("body = %q, want both open windows sorted and the closed one omitted", got[1])
		}
	default:
		t.Fatal("notifier was never called")
	}
}

// TestEngine_ReportStateActionStaysSilentWhenNothingMatches pins the decision that
// a clean night sends nothing at all.
func TestEngine_ReportStateActionStaysSilentWhenNothingMatches(t *testing.T) {
	eng, _, _, reg := newTestEngine(t)

	seedContact(t, reg, "c1", "Zara window", false)

	called := false
	eng.SetNotifier(func(_ Notification) { called = true })

	rule := &AutomationRule{
		Name: "Night Check",
		When: When{Type: "time", Time: "23:00"},
		Then: []ThenAction{
			{Type: "report_state", Report: &ReportStateAction{Key: "contact", Value: true}},
		},
	}

	if err := eng.executeThenAction(t.Context(), rule, 0, rule.Then[0], nil); err != nil {
		t.Fatalf("executeThenAction: %v", err)
	}
	if called {
		t.Error("a night with nothing open must not send a push")
	}
}

// TestEngine_ReportStateActionTitleOverride verifies an explicit title wins over
// the rule name.
func TestEngine_ReportStateActionTitleOverride(t *testing.T) {
	eng, _, _, reg := newTestEngine(t)
	seedContact(t, reg, "c1", "Front door", true)

	notified := make(chan [2]string, 1)
	eng.SetNotifier(func(n Notification) { notified <- [2]string{n.Title, n.Body} })

	rule := &AutomationRule{
		Name: "Night Check",
		When: When{Type: "time", Time: "23:00"},
		Then: []ThenAction{
			{Type: "report_state", Report: &ReportStateAction{
				Key: "contact", Value: true, Title: "Still open",
			}},
		},
	}

	if err := eng.executeThenAction(t.Context(), rule, 0, rule.Then[0], nil); err != nil {
		t.Fatalf("executeThenAction: %v", err)
	}
	select {
	case got := <-notified:
		if got[0] != "Still open" {
			t.Errorf("title = %q, want the action's override", got[0])
		}
	default:
		t.Fatal("notifier was never called")
	}
}

// TestEngine_ReportStateActionWithoutPayload verifies a payload-less action is
// skipped rather than panicking or failing the rule.
func TestEngine_ReportStateActionWithoutPayload(t *testing.T) {
	eng, _, _, _ := newTestEngine(t)

	called := false
	eng.SetNotifier(func(_ Notification) { called = true })

	rule := &AutomationRule{
		Name: "Night Check",
		When: When{Type: "time", Time: "23:00"},
		Then: []ThenAction{{Type: "report_state"}},
	}

	if err := eng.executeThenAction(t.Context(), rule, 0, rule.Then[0], nil); err != nil {
		t.Fatalf("a payload-less report must not fail the rule: %v", err)
	}
	if called {
		t.Error("a payload-less report must not send anything")
	}
}

// TestEngine_ReportStateMatchesNumericBool pins the shape mismatch that would
// otherwise make the report silently miss a device: doimus-ble-presence reports
// occupancy as 1/0 while most plugins report true/false.
func TestEngine_ReportStateMatchesNumericBool(t *testing.T) {
	eng, _, _, reg := newTestEngine(t)

	err := reg.Save(&registry.Device{
		ID:           "p1",
		Name:         "Phone presence",
		Type:         registry.TypeSensor,
		PluginID:     "ble",
		Capabilities: []string{"occupancy", "rssi"},
		State:        map[string]any{"occupancy": float64(1), "rssi": -55},
	})
	if err != nil {
		t.Fatalf("seed: %v", err)
	}

	rule := &AutomationRule{
		Name: "Presence report",
		When: When{Type: "time", Time: "08:00"},
		Then: []ThenAction{
			{Type: "report_state", Report: &ReportStateAction{Key: "occupancy", Value: true}},
		},
	}

	notified := make(chan [2]string, 1)
	eng.SetNotifier(func(n Notification) { notified <- [2]string{n.Title, n.Body} })

	if err := eng.executeThenAction(t.Context(), rule, 0, rule.Then[0], nil); err != nil {
		t.Fatalf("executeThenAction: %v", err)
	}
	select {
	case got := <-notified:
		if got[1] != "Phone presence" {
			t.Errorf("body = %q, want the device reporting numeric 1", got[1])
		}
	default:
		t.Error("a device reporting occupancy as 1 must still match an expectation of true")
	}
}

// TestValuesLooseEqual covers the bool↔number bridge and guards against the
// sloppy comparison that would make an absent state match a "false" expectation.
func TestValuesLooseEqual(t *testing.T) {
	tests := []struct {
		name string
		a, b any
		want bool
	}{
		{"both bool equal", true, true, true},
		{"both bool differ", true, false, false},
		{"bool matches numeric one", true, float64(1), true},
		{"bool matches int one", true, 1, true},
		{"bool matches numeric zero", false, float64(0), true},
		{"bool does not match numeric two", true, float64(2), false},
		{"string true does not match bool", "true", true, false},
		{"numbers equal after normalization", float64(1), int64(1), true},
		{"absent state is not false", nil, false, false},
		{"absent state is not zero", nil, float64(0), false},
		{"two absent states do not match", nil, nil, false},
		{"unrelated values differ", "open", true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := valuesLooseEqual(tt.a, tt.b); got != tt.want {
				t.Errorf("valuesLooseEqual(%#v, %#v) = %v, want %v", tt.a, tt.b, got, tt.want)
			}
		})
	}
}

// TestReportBody_TruncatesAndCounts verifies an oversized report is trimmed
// before the relay's own 1000-char slice would cut a device name mid-word, and
// that the dropped names are disclosed rather than silently lost.
func TestReportBody_TruncatesAndCounts(t *testing.T) {
	t.Run("short list is untouched", func(t *testing.T) {
		if got := reportBody([]string{"Front door", "Zara window"}); got != "Front door, Zara window" {
			t.Errorf("reportBody = %q", got)
		}
	})

	t.Run("single name has no suffix", func(t *testing.T) {
		if got := reportBody([]string{"Front door"}); got != "Front door" {
			t.Errorf("reportBody = %q, want no '+N more' suffix", got)
		}
	})

	t.Run("empty list", func(t *testing.T) {
		if got := reportBody(nil); got != "" {
			t.Errorf("reportBody = %q, want empty", got)
		}
	})

	t.Run("long list is trimmed with an accurate count", func(t *testing.T) {
		// Distinct names so the report reads deterministically.
		names := make([]string, 0, 12)
		for i := 0; i < 12; i++ {
			names = append(names, fmt.Sprintf("%s%02d", strings.Repeat("a", 100), i))
		}
		got := reportBody(names)

		if len(got) > maxReportBodyChars {
			t.Errorf("body is %d chars, over the %d cap", len(got), maxReportBodyChars)
		}
		// 900 chars of 101-char names: 8 fit (8*101 + 7*2 = 822), 9 would be 925.
		if want := " +4 more"; !strings.HasSuffix(got, want) {
			t.Errorf("body should end in %q, got %q", want, got[len(got)-30:])
		}
		// Every included name must be intact — no mid-word cut.
		for _, included := range strings.Split(got, ", ") {
			if !strings.HasPrefix(included, strings.Repeat("a", 100)) {
				t.Errorf("name %q looks truncated", included)
			}
		}
	})

	t.Run("a name too long to fit is still reported", func(t *testing.T) {
		huge := strings.Repeat("x", maxReportBodyChars+50)
		got := reportBody([]string{huge, "Front door"})
		if got != huge {
			t.Errorf("an oversized name must not vanish, got %q", got[:min(40, len(got))])
		}
	})
}

// TestDeepCopyRule_PreservesReport verifies the scheduled path's snapshot keeps
// the report payload — a copy that dropped it would make the cron fire silently
// empty.
func TestDeepCopyRule_PreservesReport(t *testing.T) {
	rule := &AutomationRule{
		ID:   "r1",
		Name: "Night Check",
		When: When{Type: "time", Time: "23:00"},
		Then: []ThenAction{
			{Type: "report_state", Report: &ReportStateAction{Key: "contact", Value: true, Title: "Still open"}},
		},
	}

	cp := deepCopyRule(rule)
	if cp.Then[0].Report == nil {
		t.Fatal("deep copy dropped the report payload")
	}
	if cp.Then[0].Report.Key != "contact" || cp.Then[0].Report.Title != "Still open" {
		t.Fatalf("deep copy mangled the report payload: %+v", cp.Then[0].Report)
	}
}

// TestBuiltInTemplates_NightCheck pins the shipped template's shape.
func TestBuiltInTemplates_NightCheck(t *testing.T) {
	var found *AutomationRule
	for _, tmpl := range BuiltInTemplates() {
		if tmpl.Name == "Night Check" {
			found = tmpl
		}
	}
	if found == nil {
		t.Fatal("Night Check template is missing")
	}
	if found.When.Type != "time" || found.When.Time != "23:00" {
		t.Errorf("trigger = %+v, want a 23:00 time trigger", found.When)
	}
	if len(found.Then) != 1 {
		t.Fatalf("want exactly one action, got %d", len(found.Then))
	}
	act := found.Then[0]
	if act.Type != "report_state" || act.Report == nil {
		t.Fatalf("action = %+v, want a report_state action", act)
	}
	if act.Report.Key != "contact" || act.Report.Value != true {
		t.Errorf("report = %+v, want contact = true", act.Report)
	}
}