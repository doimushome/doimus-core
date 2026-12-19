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

// batteryCamera is a camera whose motion flag comes from reachability rather
// than from a real event, so it declares how long the hub must hold the
// notification back.
func batteryCamera(cooldownMs float64) *registry.Device {
	return &registry.Device{
		ID:   "cam-1",
		Name: "Back Door",
		Type: registry.TypeCamera,
		Room: "Garden",
		Metadata: map[string]any{
			"notification_cooldown": map[string]any{"motion": cooldownMs},
		},
	}
}

func motionCamera() *registry.Device {
	return &registry.Device{
		ID:   "cam-2",
		Name: "Front Door",
		Type: registry.TypeCamera,
		Room: "Hall",
	}
}

// cooldownClient wires a client to a relay that answers every send with a
// well-formed body: an empty body is a decode error, which makes the sender
// retry and would look like three notifications where there was one.
func cooldownClient(t *testing.T, prefs Preferences, devices ...*registry.Device) (*Client, chan Notification) {
	t.Helper()

	store, err := registry.NewStore(":memory:", "test-secret")
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	for _, device := range devices {
		if err := store.SaveDevice(device); err != nil {
			t.Fatalf("save device: %v", err)
		}
	}

	received := make(chan Notification, 16)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var n Notification
		_ = json.NewDecoder(r.Body).Decode(&n)
		received <- n
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]int{"tokens": 1, "sent": 1})
	}))
	t.Cleanup(server.Close)

	c := New(store, slog.New(slog.DiscardHandler))
	t.Cleanup(c.Stop)
	if err := c.Configure(Config{
		Enabled: true, RelayURL: server.URL, HubID: "hub-1", PrivateKey: testPrivateKey(t),
		Prefs: prefs,
	}); err != nil {
		t.Fatalf("configure: %v", err)
	}

	return c, received
}

// waitForNotification waits for one notification and fails the test if none
// arrives.
func waitForNotification(t *testing.T, received chan Notification) Notification {
	t.Helper()
	select {
	case n := <-received:
		return n
	case <-time.After(2 * time.Second):
		t.Fatal("expected a notification, got none")
		return Notification{}
	}
}

// assertNoNotification fails the test if a notification shows up inside the
// grace period.
func assertNoNotification(t *testing.T, received chan Notification) {
	t.Helper()
	select {
	case n := <-received:
		t.Fatalf("expected no notification, got %+v", n)
	case <-time.After(300 * time.Millisecond):
	}
}

// A battery camera wakes, reports motion, sleeps and wakes again: the second
// wake must not push another notification inside the declared window.
func TestCooldownHoldsBackRepeatedMotionNotifications(t *testing.T) {
	c, received := cooldownClient(t, Preferences{Categories: map[string]bool{"motion": true}}, batteryCamera(300000))

	c.HandleStateChange("cam-1", map[string]any{"motion": true})
	waitForNotification(t, received)

	// The camera sleeps again and wakes once more: a second motion edge.
	c.HandleStateChange("cam-1", map[string]any{"motion": false})
	c.HandleStateChange("cam-1", map[string]any{"motion": true})

	assertNoNotification(t, received)
}

// The window is a rate limit, not a one-shot: once it has passed, the next
// motion event notifies again.
func TestCooldownLetsTheNextNotificationThroughAfterTheWindow(t *testing.T) {
	c, received := cooldownClient(t, Preferences{Categories: map[string]bool{"motion": true}}, batteryCamera(50))

	c.HandleStateChange("cam-1", map[string]any{"motion": true})
	waitForNotification(t, received)

	time.Sleep(100 * time.Millisecond)

	c.HandleStateChange("cam-1", map[string]any{"motion": false})
	c.HandleStateChange("cam-1", map[string]any{"motion": true})

	waitForNotification(t, received)
}

// A device that declares no cooldown notifies on every change, as before.
func TestCooldownLeavesDevicesWithoutADeclarationAlone(t *testing.T) {
	c, received := cooldownClient(t, Preferences{Categories: map[string]bool{"motion": true}}, motionCamera())

	c.HandleStateChange("cam-2", map[string]any{"motion": true})
	waitForNotification(t, received)

	c.HandleStateChange("cam-2", map[string]any{"motion": false})
	c.HandleStateChange("cam-2", map[string]any{"motion": true})
	waitForNotification(t, received)
}

// The cooldown is per state key: a debounced motion alert must not silence a
// doorbell press on the same camera.
func TestCooldownAppliesPerKey(t *testing.T) {
	c, received := cooldownClient(t, Preferences{
		Categories: map[string]bool{"motion": true, "doorbell": true},
	}, batteryCamera(300000))

	c.HandleStateChange("cam-1", map[string]any{"motion": true})
	waitForNotification(t, received)

	c.HandleStateChange("cam-1", map[string]any{"doorbell": true})
	n := waitForNotification(t, received)
	if n.Data["stateKey"] != "doorbell" {
		t.Fatalf("expected the doorbell to get through, got %+v", n)
	}
}

// The cooldown is per device: one camera's silence is another's business.
func TestCooldownAppliesPerDevice(t *testing.T) {
	c, received := cooldownClient(t, Preferences{Categories: map[string]bool{"motion": true}},
		batteryCamera(300000), motionCamera())

	c.HandleStateChange("cam-1", map[string]any{"motion": true})
	waitForNotification(t, received)

	c.HandleStateChange("cam-2", map[string]any{"motion": true})
	waitForNotification(t, received)
}

// A life-safety alert is never debounced, whatever the device declares.
func TestCooldownNeverHoldsBackASafetyKey(t *testing.T) {
	device := &registry.Device{
		ID:   "leak-1",
		Name: "Basin",
		Type: registry.TypeSensor,
		Metadata: map[string]any{
			"notification_cooldown": map[string]any{"leak": 300000},
		},
	}
	c, received := cooldownClient(t, Preferences{Categories: map[string]bool{"leak": true}}, device)

	c.HandleStateChange("leak-1", map[string]any{"leak": true})
	waitForNotification(t, received)

	c.HandleStateChange("leak-1", map[string]any{"leak": false})
	c.HandleStateChange("leak-1", map[string]any{"leak": true})
	waitForNotification(t, received)
}

// A removed device must not leave its silence behind for a device re-added
// under the same id.
func TestForgetDeviceClearsTheCooldown(t *testing.T) {
	c, received := cooldownClient(t, Preferences{Categories: map[string]bool{"motion": true}}, batteryCamera(300000))

	c.HandleStateChange("cam-1", map[string]any{"motion": true})
	waitForNotification(t, received)

	c.ForgetDevice("cam-1")

	c.HandleStateChange("cam-1", map[string]any{"motion": false})
	c.HandleStateChange("cam-1", map[string]any{"motion": true})
	waitForNotification(t, received)
}

// A camera whose lens is covered has nothing to see: its motion alerts are
// noise, so the push is held back even though the motion itself is reported.
func TestPrivacyModeSuppressesMotionNotifications(t *testing.T) {
	camera := &registry.Device{
		ID:   "cam-3",
		Name: "Masked",
		Type: registry.TypeCamera,
		State: map[string]any{
			"motion":       false,
			"privacy_mode": true,
		},
	}
	c, received := cooldownClient(t, Preferences{Categories: map[string]bool{"motion": true}}, camera)

	c.HandleStateChange("cam-3", map[string]any{"motion": true})

	assertNoNotification(t, received)
}

// The same camera with the lens uncovered notifies as before.
func TestPrivacyModeOffStillNotifies(t *testing.T) {
	camera := &registry.Device{
		ID:   "cam-4",
		Name: "Watching",
		Type: registry.TypeCamera,
		State: map[string]any{
			"motion":       false,
			"privacy_mode": false,
		},
	}
	c, received := cooldownClient(t, Preferences{Categories: map[string]bool{"motion": true}}, camera)

	c.HandleStateChange("cam-4", map[string]any{"motion": true})

	n := waitForNotification(t, received)
	if n.Data["stateKey"] != "motion" {
		t.Fatalf("expected a motion notification, got %+v", n)
	}
}

// Privacy only blinds the camera: a doorbell press on the same device is still
// worth an alert.
func TestPrivacyModeDoesNotSuppressOtherKeys(t *testing.T) {
	camera := &registry.Device{
		ID:   "cam-5",
		Name: "Masked Doorbell",
		Type: registry.TypeDoorbell,
		State: map[string]any{
			"motion":       false,
			"privacy_mode": true,
		},
	}
	c, received := cooldownClient(t, Preferences{
		Categories: map[string]bool{"motion": true, "doorbell": true},
	}, camera)

	c.HandleStateChange("cam-5", map[string]any{"doorbell": true})

	n := waitForNotification(t, received)
	if n.Data["stateKey"] != "doorbell" {
		t.Fatalf("expected the doorbell to get through, got %+v", n)
	}
}

func TestParseCooldownSpec(t *testing.T) {
	tests := []struct {
		name     string
		metadata map[string]any
		key      string
		want     time.Duration
	}{
		{
			name:     "millisecond form",
			metadata: map[string]any{"notification_cooldown": map[string]any{"motion": 300000.0}},
			key:      "motion",
			want:     5 * time.Minute,
		},
		{
			name:     "object form",
			metadata: map[string]any{"notification_cooldown": map[string]any{"motion": map[string]any{"cooldown_ms": 60000.0}}},
			key:      "motion",
			want:     time.Minute,
		},
		{
			name:     "no declaration",
			metadata: map[string]any{"ui": map[string]any{}},
			key:      "motion",
			want:     0,
		},
		{
			name:     "key not declared",
			metadata: map[string]any{"notification_cooldown": map[string]any{"motion": 300000.0}},
			key:      "doorbell",
			want:     0,
		},
		{
			name:     "zero window is no window",
			metadata: map[string]any{"notification_cooldown": map[string]any{"motion": 0.0}},
			key:      "motion",
			want:     0,
		},
		{
			name:     "malformed declaration",
			metadata: map[string]any{"notification_cooldown": "soon"},
			key:      "motion",
			want:     0,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			spec := ParseCooldownSpec(test.metadata)
			if got := spec.Window(test.key); got != test.want {
				t.Errorf("window: got %v want %v", got, test.want)
			}
		})
	}
}
