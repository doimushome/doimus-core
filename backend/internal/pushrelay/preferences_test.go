package pushrelay

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/doimus/backend/internal/registry"
)

func TestAutomationRunNotificationsDefaultOnAndRoundTrip(t *testing.T) {
	var prefs Preferences
	if !prefs.AutomationRunNotificationsEnabled() {
		t.Fatal("absent automation_run_notifications must default to on")
	}

	off := false
	prefs.AutomationRunNotifications = &off
	if prefs.AutomationRunNotificationsEnabled() {
		t.Fatal("explicit automation_run_notifications=false must disable run notifications")
	}

	data, err := json.Marshal(prefs)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var decoded Preferences
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if decoded.AutomationRunNotificationsEnabled() {
		t.Fatal("automation_run_notifications=false did not survive JSON round-trip")
	}

	var older Preferences
	if err := json.Unmarshal([]byte(`{"muted_devices":[],"categories":{},"away_only":false}`), &older); err != nil {
		t.Fatalf("unmarshal legacy preferences: %v", err)
	}
	if !older.AutomationRunNotificationsEnabled() {
		t.Fatal("legacy preferences without the field must default to on")
	}
}

func TestConfigurePersistsAutomationRunNotificationOptOut(t *testing.T) {
	c := newTestClient(t)
	off := false
	if err := c.Configure(Config{
		Enabled:  true,
		RelayURL: "https://relay.example",
		Prefs:    Preferences{AutomationRunNotifications: &off},
	}); err != nil {
		t.Fatalf("configure: %v", err)
	}
	if c.Prefs().AutomationRunNotificationsEnabled() {
		t.Fatal("configure dropped the automation-run opt-out")
	}
}

func TestEffectiveRulesCompilesEnabledCategories(t *testing.T) {
	c := newTestClient(t)

	err := c.Configure(Config{
		Enabled:  true,
		RelayURL: "https://relay.example",
		Rules:    []Rule{{Key: "custom", Value: "1"}},
		Prefs: Preferences{
			Categories: map[string]bool{
				"motion": true,
				"leak":   true,
				"gas":    false,
			},
		},
	})
	if err != nil {
		t.Fatalf("configure: %v", err)
	}

	rules := c.EffectiveRules()

	// Catalog order is preserved, disabled categories are dropped, and custom
	// rules are appended last.
	want := []Rule{
		{Key: "motion", Value: "true"},
		{Key: "leak", Value: "true"},
		{Key: "custom", Value: "1"},
	}
	if len(rules) != len(want) {
		t.Fatalf("effective rules: got %+v want %+v", rules, want)
	}
	for i := range want {
		if rules[i] != want[i] {
			t.Errorf("rule %d: got %+v want %+v", i, rules[i], want[i])
		}
	}
}

func TestEffectiveRulesWithNoPreferencesAreJustTheCustomRules(t *testing.T) {
	c := newTestClient(t)

	if err := c.Configure(Config{
		Enabled:  true,
		RelayURL: "https://relay.example",
		Rules:    []Rule{{Key: "doorbell", Value: "true"}},
	}); err != nil {
		t.Fatalf("configure: %v", err)
	}

	rules := c.EffectiveRules()
	if len(rules) != 1 || rules[0].Key != "doorbell" {
		t.Fatalf("expected only the custom rule, got %+v", rules)
	}
}

func TestPreferencesSurviveDisablingAndAReload(t *testing.T) {
	store, err := registry.NewStore(":memory:", "test-secret")
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	defer store.Close()

	first := New(store, slog.New(slog.DiscardHandler))
	if err := first.Configure(Config{
		Enabled:    true,
		RelayURL:   "https://relay.example",
		HubID:      "hub-1",
		PrivateKey: testPrivateKey(t),
		Prefs:      Preferences{MutedDevices: []string{"cam-1"}, Categories: map[string]bool{"leak": true}},
	}); err != nil {
		t.Fatalf("configure: %v", err)
	}

	// Disabling clears the relay credential; the choice of what to be notified
	// about must survive so re-enabling does not silently reset it.
	cfg := first.Config()
	cfg.Enabled = false
	if err := first.Configure(cfg); err != nil {
		t.Fatalf("disable: %v", err)
	}
	first.Stop()

	second := New(store, slog.New(slog.DiscardHandler))
	defer second.Stop()

	prefs := second.Prefs()
	if !prefs.IsMuted("cam-1") {
		t.Errorf("expected cam-1 to stay muted, got %+v", prefs.MutedDevices)
	}
	if !prefs.Categories["leak"] {
		t.Errorf("expected the leak category to stay enabled, got %+v", prefs.Categories)
	}
}

func TestStatusExposesTheCategoryCatalog(t *testing.T) {
	c := newTestClient(t)

	status := c.Status()
	if len(status.Categories) != len(BuiltinCategories) {
		t.Fatalf("status categories: got %d want %d", len(status.Categories), len(BuiltinCategories))
	}
	if status.Categories[0] != BuiltinCategories[0] {
		t.Errorf("first category: got %+v want %+v", status.Categories[0], BuiltinCategories[0])
	}
}

func TestIsMuted(t *testing.T) {
	prefs := Preferences{MutedDevices: []string{"cam-1", "lock-2"}}

	if !prefs.IsMuted("cam-1") {
		t.Error("expected cam-1 to be muted")
	}
	if prefs.IsMuted("cam-3") {
		t.Error("expected cam-3 not to be muted")
	}
}

func TestValidateQuietHours(t *testing.T) {
	tests := []struct {
		name  string
		prefs Preferences
		want  string
	}{
		{"disabled needs nothing", Preferences{}, ""},
		{"a valid overnight window", Preferences{QuietHours: QuietHours{Enabled: true, Start: "20:00", End: "07:00"}}, ""},
		{"a valid same-day window", Preferences{QuietHours: QuietHours{Enabled: true, Start: "09:00", End: "17:00"}}, ""},
		{"a bad start", Preferences{QuietHours: QuietHours{Enabled: true, Start: "8pm", End: "07:00"}}, "quiet_hours.start must be HH:MM"},
		{"a bad end", Preferences{QuietHours: QuietHours{Enabled: true, Start: "20:00", End: "25:00"}}, "quiet_hours.end must be HH:MM"},
		{"equal times fire nowhere", Preferences{QuietHours: QuietHours{Enabled: true, Start: "20:00", End: "20:00"}}, "quiet_hours.start and end must differ"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := test.prefs.Validate(); got != test.want {
				t.Errorf("validate: got %q want %q", got, test.want)
			}
		})
	}
}

func TestInQuietHours(t *testing.T) {
	// Fixed instants in local time, so the assertion does not depend on when the
	// suite runs — the window is evaluated in the hub's local zone.
	instant := func(hour, minute int) time.Time {
		return time.Date(2026, 1, 1, hour, minute, 0, 0, time.Local)
	}

	tests := []struct {
		name string
		qh   QuietHours
		at   time.Time
		want bool
	}{
		{"disabled is never quiet", QuietHours{Enabled: false, Start: "00:00", End: "23:59"}, instant(12, 0), false},
		{"same-day: inside", QuietHours{Enabled: true, Start: "09:00", End: "17:00"}, instant(12, 0), true},
		{"same-day: at start", QuietHours{Enabled: true, Start: "09:00", End: "17:00"}, instant(9, 0), true},
		{"same-day: at end is exclusive", QuietHours{Enabled: true, Start: "09:00", End: "17:00"}, instant(17, 0), false},
		{"same-day: before", QuietHours{Enabled: true, Start: "09:00", End: "17:00"}, instant(8, 59), false},
		{"overnight: before midnight", QuietHours{Enabled: true, Start: "20:00", End: "07:00"}, instant(23, 30), true},
		{"overnight: after midnight", QuietHours{Enabled: true, Start: "20:00", End: "07:00"}, instant(3, 0), true},
		{"overnight: at start", QuietHours{Enabled: true, Start: "20:00", End: "07:00"}, instant(20, 0), true},
		{"overnight: at end is exclusive", QuietHours{Enabled: true, Start: "20:00", End: "07:00"}, instant(7, 0), false},
		{"overnight: midday is free", QuietHours{Enabled: true, Start: "20:00", End: "07:00"}, instant(12, 0), false},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := test.qh.InQuietHours(test.at); got != test.want {
				t.Errorf("inQuietHours: got %v want %v", got, test.want)
			}
		})
	}
}

func TestIsSafetyKey(t *testing.T) {
	for _, key := range []string{"leak", "smoke", "gas"} {
		if !isSafetyKey(key) {
			t.Errorf("expected %q to be a safety key", key)
		}
	}
	for _, key := range []string{"contact", "motion", "doorbell", "pm25"} {
		if isSafetyKey(key) {
			t.Errorf("expected %q not to be a safety key", key)
		}
	}
}

func TestIsWhileHomeKey(t *testing.T) {
	for _, key := range []string{"doorbell", "contact", "locked"} {
		if !isWhileHomeKey(key) {
			t.Errorf("expected %q to be a while-home key", key)
		}
	}
	for _, key := range []string{"motion", "occupancy", "battery_low", "leak", "pm25"} {
		if isWhileHomeKey(key) {
			t.Errorf("expected %q not to be a while-home key", key)
		}
	}
}

func TestCategoryPush(t *testing.T) {
	if got := categoryPush("motion", "true"); got != "Motion" {
		t.Errorf("motion push: got %q", got)
	}
	if got := categoryPush("locked", "false"); got != "Unlocked" {
		t.Errorf("locked push: got %q", got)
	}
	// A custom rule has no built-in copy.
	if got := categoryPush("pm25", "5"); got != "" {
		t.Errorf("custom push: got %q want empty", got)
	}
}

// The banner body must be shorter than the toggle label it was curated from: the
// two copies exist precisely so the notification can be terser than the UI.
func TestBuiltinCategoriesCarryBothCopies(t *testing.T) {
	for _, category := range BuiltinCategories {
		if category.Label == "" {
			t.Errorf("%s: empty UI label", category.Key)
		}
		if category.Push == "" {
			t.Errorf("%s: empty push copy", category.Key)
			continue
		}
		if len(category.Push) > len(category.Label) {
			t.Errorf("%s: push copy %q is longer than label %q", category.Key, category.Push, category.Label)
		}
	}
}

// TestHandleStateChangeNamesTheDeviceAndMutes is the end-to-end guard: it drives
// the real queue and asserts both the notification text and that a muted device
// never reaches the relay. The sentinel relies on the queue being FIFO — a muted
// notification would arrive first if the veto were missing.
func TestHandleStateChangeNamesTheDeviceAndMutes(t *testing.T) {
	received := make(chan Notification, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var n Notification
		_ = json.NewDecoder(r.Body).Decode(&n)
		received <- n
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	store, err := registry.NewStore(":memory:", "test-secret")
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	defer store.Close()
	if err := store.SaveDevice(&registry.Device{ID: "cam-2", Name: "Front Door", Type: registry.TypeCamera}); err != nil {
		t.Fatalf("save device: %v", err)
	}

	c := New(store, slog.New(slog.DiscardHandler))
	t.Cleanup(c.Stop)
	if err := c.Configure(Config{
		Enabled: true, RelayURL: server.URL, HubID: "hub-1", PrivateKey: testPrivateKey(t),
		Prefs: Preferences{Categories: map[string]bool{"motion": true}, MutedDevices: []string{"cam-1"}},
	}); err != nil {
		t.Fatalf("configure: %v", err)
	}

	c.HandleStateChange("cam-1", map[string]any{"motion": true}) // muted, must not queue
	c.HandleStateChange("cam-2", map[string]any{"motion": true}) // not muted

	select {
	case n := <-received:
		if n.Title != "Front Door" {
			t.Errorf("title: got %q want %q", n.Title, "Front Door")
		}
		if n.Body != "Motion" {
			t.Errorf("body: got %q want %q", n.Body, "Motion")
		}
		if n.Data["deviceId"] != "cam-2" {
			t.Errorf("muted device reached the relay: %+v", n)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for the notification")
	}
}

func TestHandleStateChangeFallsBackForCustomRules(t *testing.T) {
	received := make(chan Notification, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var n Notification
		_ = json.NewDecoder(r.Body).Decode(&n)
		received <- n
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	c := newTestClient(t)
	if err := c.Configure(Config{
		Enabled: true, RelayURL: server.URL, HubID: "hub-1", PrivateKey: testPrivateKey(t),
		Rules: []Rule{{Key: "pm25", Value: "42"}},
	}); err != nil {
		t.Fatalf("configure: %v", err)
	}

	c.HandleStateChange("air-1", map[string]any{"pm25": 42.0})

	select {
	case n := <-received:
		if n.Title != "Doimus" {
			t.Errorf("title: got %q want %q", n.Title, "Doimus")
		}
		if n.Body != "pm25: 42" {
			t.Errorf("body: got %q want %q", n.Body, "pm25: 42")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for the notification")
	}
}

// notificationRecorder wires a client to a server that captures every
// notification it receives, and seeds the device row the client resolves its
// name and room from. It is the contact+leak alert setup most of these tests
// share; gatedClient is the general form.
func notificationRecorder(t *testing.T, device *registry.Device) (*Client, chan Notification) {
	t.Helper()

	var devices []*registry.Device
	if device != nil {
		devices = append(devices, device)
	}
	return gatedClient(t, Preferences{Categories: map[string]bool{"contact": true, "leak": true}}, devices...)
}

// A poller that keeps re-reporting an already-open window must notify once, not
// on every update that happens to carry the state — the registry hook fires on
// every plugin report, including the ones that change nothing.
func TestHandleStateChangeOnlyNotifiesOnAChange(t *testing.T) {
	// Persisted shut, so the first open is a genuine change.
	c, received := notificationRecorder(t, &registry.Device{
		ID:    "win-1",
		Name:  "Kitchen Window",
		Type:  registry.TypeSensor,
		Room:  "Kitchen",
		State: map[string]any{"contact": false},
	})

	c.HandleStateChange("win-1", map[string]any{"contact": true})                      // opens
	c.HandleStateChange("win-1", map[string]any{"contact": true})                      // still open
	c.HandleStateChange("win-1", map[string]any{"contact": false})                     // closes
	c.HandleStateChange("win-1", map[string]any{"contact": true, "temperature": 21.0}) // temperature moved, window did not
	c.HandleStateChange("win-1", map[string]any{"contact": true})                      // re-report of the same open

	var got []Notification
	for len(got) < 2 {
		select {
		case n := <-received:
			got = append(got, n)
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for notifications, got %d", len(got))
		}
	}

	select {
	case n := <-received:
		t.Fatalf("expected exactly two notifications, got a third: %+v", n)
	case <-time.After(200 * time.Millisecond):
	}

	if got[0].Title != "Kitchen Window" {
		t.Errorf("title: got %q want %q", got[0].Title, "Kitchen Window")
	}
	// "Kitchen Window" already names its room, so the body must not repeat it.
	if got[0].Body != "Opened" {
		t.Errorf("body: got %q want %q", got[0].Body, "Opened")
	}
}

// A device whose name does not name its room still gets the location, or the
// banner would say "Opened" without saying opened where.
func TestNotificationBodyAddsTheRoomTheNameDoesNotSay(t *testing.T) {
	body := notificationBody(Rule{Key: "contact", Value: "true"}, "Front Door", "Kitchen", "")
	if body != "Opened · Kitchen" {
		t.Errorf("body: got %q want %q", body, "Opened · Kitchen")
	}

	// Nothing to add when the device has no room.
	if body := notificationBody(Rule{Key: "contact", Value: "true"}, "Front Door", "", ""); body != "Opened" {
		t.Errorf("body without a room: got %q want %q", body, "Opened")
	}

	// A device with no name has the room promoted to the title, so repeating it
	// in the body would reintroduce the duplication.
	if body := notificationBody(Rule{Key: "contact", Value: "true"}, "", "Kitchen", ""); body != "Opened" {
		t.Errorf("body without a name: got %q want %q", body, "Opened")
	}
}

// The room match is on whole words: a room of "Kit" must not be considered
// already named by "Kitchen", or that device would lose its location entirely.
func TestNotificationBodyMatchesTheRoomOnWholeWords(t *testing.T) {
	body := notificationBody(Rule{Key: "contact", Value: "true"}, "Kitchen Island", "Kit", "")
	if body != "Opened · Kit" {
		t.Errorf("body: got %q want %q", body, "Opened · Kit")
	}
}

func TestNotificationBodyLocalized(t *testing.T) {
	if got := notificationBody(Rule{Key: "motion", Value: "true"}, "Corridoio", "", "it"); got != "Movimento" {
		t.Errorf("it motion: got %q want %q", got, "Movimento")
	}
	if got := notificationBody(Rule{Key: "contact", Value: "true"}, "Front Door", "Kitchen", "it"); got != "Aperto · Kitchen" {
		t.Errorf("it contact: got %q want %q", got, "Aperto · Kitchen")
	}
	if got := notificationBody(Rule{Key: "motion", Value: "true"}, "Hallway", "", "unknown-tag"); got != "Motion" {
		t.Errorf("unknown language fallback: got %q want %q", got, "Motion")
	}
}

func TestStatusLocalizesCategories(t *testing.T) {
	cat := newTestClient(t)
	cat.SetLanguage("it")
	status := cat.Status()
	for _, category := range status.Categories {
		if category.Key == "motion" {
			if category.Label != "Movimento rilevato" {
				t.Errorf("motion label: got %q want %q", category.Label, "Movimento rilevato")
			}
			if category.Push != "Movimento" {
				t.Errorf("motion push: got %q want %q", category.Push, "Movimento")
			}
		}
		if category.Key == "contact" && category.Label != "Porta o finestra aperta" {
			t.Errorf("contact label: got %q want %q", category.Label, "Porta o finestra aperta")
		}
	}
}

func TestNotificationTitleFallsBackToTheRoomThenTheHub(t *testing.T) {
	if got := notificationTitle("Front Door", "Kitchen"); got != "Front Door" {
		t.Errorf("named device: got %q", got)
	}
	if got := notificationTitle("", "Kitchen"); got != "Kitchen" {
		t.Errorf("unnamed device: got %q want %q", got, "Kitchen")
	}
	if got := notificationTitle("", ""); got != "Doimus" {
		t.Errorf("unknown device: got %q want %q", got, "Doimus")
	}
}

func TestRoomAlreadyNamed(t *testing.T) {
	cases := []struct {
		name string
		room string
		want bool
	}{
		{"Kitchen Window", "Kitchen", true},
		{"Portafinestra Cucina", "Cucina", true},   // the reported case, in Italian
		{"Portafinestra Cucina", "Kitchen", false}, // a different language is not a match
		{"kitchen window", "Kitchen", true},        // case-insensitive
		{"Kitchen-Door", "Kitchen", true},          // punctuation is not a boundary failure
		{"Kitchen  Window", "Kitchen", true},       // repeated spacing
		{"Kitchenette", "Kitchen", false},          // word-bounded, not a substring
		{"Kitchen Island", "Kit", false},           // a prefix of a word is not a whole word
		{"Living Room Lamp", "Living Room", true},  // multi-word rooms match as a phrase
		{"Living Room", "Living Room", true},       // the whole name
		{"Attic", "Kitchen", false},
		{"Cucina Città", "città", true}, // accented letters are letters, not boundaries
	}

	for _, tc := range cases {
		if got := roomAlreadyNamed(tc.name, tc.room); got != tc.want {
			t.Errorf("roomAlreadyNamed(%q, %q): got %v want %v", tc.name, tc.room, got, tc.want)
		}
	}
}

// A hub restart must not re-notify for a state that was already active: plugins
// re-report their current state on every start, so the baseline is seeded from
// the persisted state rather than left empty.
func TestHandleStateChangeDoesNotReNotifyAfterARestart(t *testing.T) {
	c, received := notificationRecorder(t, &registry.Device{
		ID:    "leak-1",
		Name:  "Boiler Leak Sensor",
		Type:  registry.TypeSensor,
		Room:  "Cellar",
		State: map[string]any{"leak": true},
	})

	c.HandleStateChange("leak-1", map[string]any{"leak": true})

	select {
	case n := <-received:
		t.Fatalf("expected no notification for an unchanged state, got %+v", n)
	case <-time.After(300 * time.Millisecond):
	}
}

// A removed device's baseline must be dropped. Otherwise a device re-added under
// the same id in an already-active state never alerts, because the stale
// baseline says it was already true.
func TestForgetDeviceClearsTheBaseline(t *testing.T) {
	c, received := notificationRecorder(t, &registry.Device{
		ID:    "leak-1",
		Name:  "Boiler Leak Sensor",
		Type:  registry.TypeSensor,
		Room:  "Cellar",
		State: map[string]any{"leak": true},
	})

	// Matches the seeded baseline: no notification.
	c.HandleStateChange("leak-1", map[string]any{"leak": true})

	c.ForgetDevice("leak-1")

	// Baseline gone, so this counts as a first-ever event and must notify.
	c.HandleStateChange("leak-1", map[string]any{"leak": true})

	select {
	case n := <-received:
		if n.Data["deviceId"] != "leak-1" {
			t.Fatalf("notification for the wrong device: %+v", n)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("expected a notification after the baseline was forgotten")
	}
}
