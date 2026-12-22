package pushrelay

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/doimus/backend/internal/presence"
	"github.com/doimus/backend/internal/registry"
)

// testPrivateKey returns a fresh Ed25519 private key, base64url-encoded the way
// the hub stores it.
func testPrivateKey(t *testing.T) string {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatalf("generate test key: %v", err)
	}
	return base64.RawURLEncoding.EncodeToString(priv)
}

func newTestClient(t *testing.T) *Client {
	t.Helper()

	store, err := registry.NewStore(":memory:", "test-secret")
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	t.Cleanup(func() { store.Close() })

	c := New(store, slog.New(slog.DiscardHandler))
	t.Cleanup(c.Stop)
	return c
}

func TestEnrollStoresCredentialAndIsIdempotent(t *testing.T) {
	var calls int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		_ = json.NewEncoder(w).Encode(map[string]string{"hub_id": "hub-123"})
	}))
	defer server.Close()

	c := newTestClient(t)
	if err := c.Configure(Config{Enabled: true, RelayURL: server.URL}); err != nil {
		t.Fatalf("configure: %v", err)
	}
	if err := c.Enroll(context.Background()); err != nil {
		t.Fatalf("enroll: %v", err)
	}

	status := c.Status()
	if !status.Enrolled || status.HubID != "hub-123" {
		t.Fatalf("expected to be enrolled as hub-123, got %+v", status)
	}

	// Enrolling again must not mint a second credential.
	if err := c.Enroll(context.Background()); err != nil {
		t.Fatalf("second enroll: %v", err)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Errorf("relay enroll calls: got %d want 1", got)
	}
}

func TestEnrollRefusedWhileDisabled(t *testing.T) {
	c := newTestClient(t)

	if err := c.Enroll(context.Background()); err == nil {
		t.Fatal("expected an error enrolling while push is disabled")
	}
}

func TestRegisterDeviceSignsTheRequest(t *testing.T) {
	privateKey := testPrivateKey(t)
	rawKey, _ := base64.RawURLEncoding.DecodeString(privateKey)
	publicKey := ed25519.PrivateKey(rawKey).Public().(ed25519.PublicKey)

	var gotHubID, gotTimestamp, gotSignature string
	var body map[string]string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHubID = r.Header.Get("X-Hub-Id")
		gotTimestamp = r.Header.Get("X-Timestamp")
		gotSignature = r.Header.Get("X-Signature")
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)

		// Verify the signature the way the relay will.
		sig, err := base64.RawURLEncoding.DecodeString(gotSignature)
		if err != nil {
			t.Errorf("signature is not base64url: %v", err)
		}
		digest := sha256.Sum256(raw)
		message := gotTimestamp + "." + r.Method + "." + r.URL.Path + "." + hex.EncodeToString(digest[:])
		if !ed25519.Verify(publicKey, []byte(message), sig) {
			t.Errorf("signature does not verify for message %q", message)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	c := newTestClient(t)
	if err := c.Configure(Config{Enabled: true, RelayURL: server.URL, HubID: "hub-1", PrivateKey: privateKey}); err != nil {
		t.Fatalf("configure: %v", err)
	}

	if err := c.RegisterDevice(context.Background(), "device-token", "ios"); err != nil {
		t.Fatalf("register: %v", err)
	}

	if gotHubID != "hub-1" {
		t.Errorf("x-hub-id: got %q want %q", gotHubID, "hub-1")
	}
	if gotSignature == "" {
		t.Error("x-signature header missing")
	}
	if ts, err := strconv.ParseInt(gotTimestamp, 10, 64); err != nil {
		t.Errorf("x-timestamp %q is not a unix time: %v", gotTimestamp, err)
	} else if delta := time.Now().Unix() - ts; delta < -60 || delta > 60 {
		t.Errorf("x-timestamp %d is %d seconds from now", ts, delta)
	}
	if body["token"] != "device-token" || body["platform"] != "ios" {
		t.Errorf("body: got %+v", body)
	}
}

func TestUnregisterDeviceSignsTheRequest(t *testing.T) {
	privateKey := testPrivateKey(t)
	rawKey, _ := base64.RawURLEncoding.DecodeString(privateKey)
	publicKey := ed25519.PrivateKey(rawKey).Public().(ed25519.PublicKey)

	var gotHubID, gotTimestamp, gotSignature string
	var body map[string]string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/unregister" {
			t.Errorf("path: got %q want /v1/unregister", r.URL.Path)
		}
		gotHubID = r.Header.Get("X-Hub-Id")
		gotTimestamp = r.Header.Get("X-Timestamp")
		gotSignature = r.Header.Get("X-Signature")
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)

		sig, err := base64.RawURLEncoding.DecodeString(gotSignature)
		if err != nil {
			t.Errorf("signature is not base64url: %v", err)
		}
		digest := sha256.Sum256(raw)
		message := gotTimestamp + "." + r.Method + "." + r.URL.Path + "." + hex.EncodeToString(digest[:])
		if !ed25519.Verify(publicKey, []byte(message), sig) {
			t.Errorf("signature does not verify for message %q", message)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	c := newTestClient(t)
	if err := c.Configure(Config{Enabled: true, RelayURL: server.URL, HubID: "hub-1", PrivateKey: privateKey}); err != nil {
		t.Fatalf("configure: %v", err)
	}

	if err := c.UnregisterDevice(context.Background(), "device-token", "ios"); err != nil {
		t.Fatalf("unregister: %v", err)
	}

	if gotHubID != "hub-1" {
		t.Errorf("x-hub-id: got %q want %q", gotHubID, "hub-1")
	}
	if gotSignature == "" {
		t.Error("x-signature header missing")
	}
	if body["token"] != "device-token" || body["platform"] != "ios" {
		t.Errorf("body: got %+v", body)
	}
}

func TestUnregisterDeviceDropsRememberedTokenWhenUnenrolled(t *testing.T) {
	var registrations []map[string]string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/enroll":
			_ = json.NewEncoder(w).Encode(map[string]string{"hub_id": "hub-1"})
		case "/v1/register":
			raw, _ := io.ReadAll(r.Body)
			var body map[string]string
			_ = json.Unmarshal(raw, &body)
			registrations = append(registrations, body)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	c := newTestClient(t)
	if err := c.Configure(Config{Enabled: true, RelayURL: server.URL}); err != nil {
		t.Fatalf("configure: %v", err)
	}
	if err := c.RegisterDevice(context.Background(), "token", "ios"); err != nil {
		t.Fatalf("register before enrollment: %v", err)
	}
	if err := c.UnregisterDevice(context.Background(), "token", "ios"); err != nil {
		t.Fatalf("unregister before enrollment: %v", err)
	}
	if err := c.Enroll(context.Background()); err != nil {
		t.Fatalf("enroll: %v", err)
	}
	if len(registrations) != 0 {
		t.Fatalf("disconnected token was replayed on enrollment: %+v", registrations)
	}
}

func TestRegisterDeviceIsRememberedUntilEnrollment(t *testing.T) {
	var registrations []map[string]string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/enroll":
			_ = json.NewEncoder(w).Encode(map[string]string{"hub_id": "hub-1"})
		case "/v1/register":
			raw, _ := io.ReadAll(r.Body)
			var body map[string]string
			_ = json.Unmarshal(raw, &body)
			registrations = append(registrations, body)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	c := newTestClient(t)
	if err := c.Configure(Config{Enabled: true, RelayURL: server.URL}); err != nil {
		t.Fatalf("configure: %v", err)
	}

	// A token that arrives before the relay key exists must not fail: the app
	// cannot tell why, and dropping it leaves the relay with no device at all.
	if err := c.RegisterDevice(context.Background(), "token", "ios"); err != nil {
		t.Fatalf("register before enrollment: %v", err)
	}
	if len(registrations) != 0 {
		t.Fatalf("expected no relay call before enrollment, got %d", len(registrations))
	}

	if err := c.Enroll(context.Background()); err != nil {
		t.Fatalf("enroll: %v", err)
	}

	if len(registrations) != 1 {
		t.Fatalf("expected the token to be replayed after enrollment, got %d registrations", len(registrations))
	}
	if registrations[0]["token"] != "token" || registrations[0]["platform"] != "ios" {
		t.Errorf("replayed body: got %+v", registrations[0])
	}
}

func TestDisablingClearsTheRelayKey(t *testing.T) {
	c := newTestClient(t)
	if err := c.Configure(Config{Enabled: true, RelayURL: "https://relay.example", HubID: "hub-1", PrivateKey: testPrivateKey(t)}); err != nil {
		t.Fatalf("configure: %v", err)
	}
	if !c.Status().Enrolled {
		t.Fatal("expected to be enrolled after configuring a key")
	}

	// Disabling clears the key so that re-enabling re-enrolls, which is the
	// recovery path if the relay ever loses this hub.
	if err := c.Configure(Config{Enabled: false, RelayURL: "https://relay.example"}); err != nil {
		t.Fatalf("disable: %v", err)
	}

	status := c.Status()
	if status.Enrolled || status.HubID != "" {
		t.Fatalf("disabling should clear the credential, got %+v", status)
	}
}

func TestRecoverySecretIsSentAndSurvivesDisable(t *testing.T) {
	privateKey := testPrivateKey(t)

	var gotSecret string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/register" {
			raw, _ := io.ReadAll(r.Body)
			var body map[string]string
			_ = json.Unmarshal(raw, &body)
			gotSecret = body["recovery_secret"]
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	c := newTestClient(t)
	if err := c.Configure(Config{Enabled: true, RelayURL: server.URL, HubID: "hub-1", PrivateKey: privateKey}); err != nil {
		t.Fatalf("configure: %v", err)
	}

	if err := c.RegisterDevice(context.Background(), "device-token", "ios"); err != nil {
		t.Fatalf("register: %v", err)
	}
	if gotSecret == "" {
		t.Fatal("expected the recovery secret to be sent on register")
	}

	persisted, err := c.store.GetEncryptedConfig(configKeyRecoverySecret)
	if err != nil || persisted == "" {
		t.Fatalf("recovery secret not persisted: %v", err)
	}

	// Disabling clears the relay identity but must keep the recovery secret so a
	// later re-enroll can authorize the token move to the fresh hub id.
	if err := c.Configure(Config{Enabled: false, RelayURL: server.URL}); err != nil {
		t.Fatalf("disable: %v", err)
	}
	cfg := c.Config()
	if cfg.HubID != "" || cfg.PrivateKey != "" {
		t.Fatalf("disable should clear hub identity, got %+v", cfg)
	}
	if cfg.RecoverySecret != gotSecret {
		t.Fatalf("recovery secret must survive disable: got %q want %q", cfg.RecoverySecret, gotSecret)
	}
}

func TestConfigurationSurvivesAReload(t *testing.T) {
	store, err := registry.NewStore(":memory:", "test-secret")
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	defer store.Close()

	first := New(store, slog.New(slog.DiscardHandler))
	if err := first.Configure(Config{
		Enabled:    true,
		RelayURL:   "https://relay.example",
		HubID:      "hub-9",
		PrivateKey: testPrivateKey(t),
		Rules:      []Rule{{Key: "doorbell", Value: "true"}},
	}); err != nil {
		t.Fatalf("configure: %v", err)
	}
	first.Stop()

	second := New(store, slog.New(slog.DiscardHandler))
	defer second.Stop()

	status := second.Status()
	if !status.Enrolled || status.HubID != "hub-9" {
		t.Fatalf("expected the credential to persist, got %+v", status)
	}
	if len(status.Rules) != 1 || status.Rules[0].Key != "doorbell" {
		t.Fatalf("expected the rules to persist, got %+v", status.Rules)
	}
}

func TestMatchingRules(t *testing.T) {
	rules := []Rule{
		{Key: "doorbell", Value: "true"},
		{Key: "leak", Value: "true"},
		{DeviceID: "other-device", Key: "motion", Value: "true"},
	}

	tests := []struct {
		name     string
		deviceID string
		state    map[string]any
		want     int
	}{
		{"matches a boolean true", "ring-1", map[string]any{"doorbell": true}, 1},
		{"ignores a false value", "ring-1", map[string]any{"doorbell": false}, 0},
		{"ignores an absent key", "ring-1", map[string]any{"battery": 12.0}, 0},
		{"matches several rules", "ring-1", map[string]any{"doorbell": true, "leak": true}, 2},
		{"respects the device filter", "ring-1", map[string]any{"motion": true}, 0},
		{"fires for the named device", "other-device", map[string]any{"motion": true}, 1},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := len(matchingRules(rules, test.deviceID, test.state)); got != test.want {
				t.Errorf("matches: got %d want %d", got, test.want)
			}
		})
	}
}

func TestMatchValueAcceptsPluginShapes(t *testing.T) {
	tests := []struct {
		state any
		want  string
		match bool
	}{
		{true, "true", true},
		{false, "true", false},
		{21.0, "21", true},
		{21.5, "21.5", true},
		{"ringing", "ringing", true},
		{nil, "null", true},
	}

	for _, test := range tests {
		if got := matchValue(test.state, test.want); got != test.match {
			t.Errorf("matchValue(%v, %q): got %v want %v", test.state, test.want, got, test.match)
		}
	}
}

func TestNotifyIsIgnoredWhileDisabled(t *testing.T) {
	c := newTestClient(t)

	c.Notify(Notification{Title: "should not queue"})

	if got := c.Status().Queued; got != 0 {
		t.Errorf("queued: got %d want 0", got)
	}
}

// ─── Quiet hours + away-only gating ──────────────────────────────────────────

// gatedClient wires a client to capturing settings with explicit preferences.
func gatedClient(t *testing.T, prefs Preferences, devices ...*registry.Device) (*Client, chan Notification) {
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
		w.WriteHeader(http.StatusOK)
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

// quietWindowAround returns a window guaranteed to contain now, so the gating
// tests do not depend on the hour the suite happens to run at.
func quietWindowAround(now time.Time) QuietHours {
	return QuietHours{
		Enabled: true,
		Start:   now.Add(-time.Hour).Format("15:04"),
		End:     now.Add(time.Hour).Format("15:04"),
	}
}

func contactWindow() *registry.Device {
	return &registry.Device{ID: "win-1", Name: "Kitchen Window", Type: registry.TypeSensor, Room: "Kitchen"}
}

// presenceFeeder is a BLE person tracker reporting the given occupancy.
func presenceFeeder(occupied bool) *registry.Device {
	occupancy := 0
	if occupied {
		occupancy = 1
	}
	return &registry.Device{
		ID: "ble-me", Name: "Me", Type: registry.TypeSensor,
		Capabilities: []string{"occupancy", "rssi"},
		State:        map[string]any{"occupancy": occupancy},
	}
}

// quiet hours: a door/window alert waits for morning, a leak does not.
func TestQuietHoursSuppressesButSafetyBypasses(t *testing.T) {
	c, received := gatedClient(t, Preferences{
		Categories: map[string]bool{"contact": true, "leak": true},
		QuietHours: quietWindowAround(time.Now()),
	}, contactWindow())

	c.HandleStateChange("win-1", map[string]any{"contact": true}) // non-safety, suppressed
	c.HandleStateChange("win-1", map[string]any{"leak": true})    // safety, must pass

	select {
	case n := <-received:
		if n.Data["stateKey"] != "leak" {
			t.Fatalf("expected only the leak to be delivered, got %+v", n)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("expected the safety alert to bypass quiet hours")
	}
}

func TestAwayOnlySuppressesWhileHome(t *testing.T) {
	c, received := gatedClient(t, Preferences{
		Categories: map[string]bool{"motion": true},
		AwayOnly:   true,
	},
		&registry.Device{ID: "cam-1", Name: "Hall Camera", Type: registry.TypeCamera, Room: "Hall"},
		presenceFeeder(true),
	)

	if !c.Status().PresenceAvailable {
		t.Error("expected presence to be reported as available")
	}

	c.HandleStateChange("cam-1", map[string]any{"motion": true})

	select {
	case n := <-received:
		t.Fatalf("expected no notification while home, got %+v", n)
	case <-time.After(300 * time.Millisecond):
	}
}

// While-home keys (doorbell, contact, locked) are news even when somebody is
// home; Ring's doorbell is the motivating case.
func TestAwayOnlyDeliversWhileHomeKeysWhileHome(t *testing.T) {
	cases := []struct {
		key   string
		value any
	}{
		{"doorbell", true},
		{"contact", true},
		{"locked", false},
	}

	for _, tc := range cases {
		t.Run(tc.key, func(t *testing.T) {
			c, received := gatedClient(t, Preferences{
				Categories: map[string]bool{tc.key: true},
				AwayOnly:   true,
			},
				&registry.Device{ID: "dev-1", Name: "Front Door", Type: registry.TypeSensor, Room: "Hall"},
				presenceFeeder(true),
			)

			c.HandleStateChange("dev-1", map[string]any{tc.key: tc.value})

			select {
			case n := <-received:
				if n.Data["stateKey"] != tc.key {
					t.Fatalf("unexpected notification: %+v", n)
				}
			case <-time.After(3 * time.Second):
				t.Fatalf("expected %s to notify while home", tc.key)
			}
		})
	}
}

// The while-home bypass still obeys quiet hours: a doorbell at 3am waits for
// morning unless it is a life-safety key.
func TestWhileHomeAlertRespectsQuietHours(t *testing.T) {
	c, received := gatedClient(t, Preferences{
		Categories: map[string]bool{"doorbell": true},
		AwayOnly:   true,
		QuietHours: quietWindowAround(time.Now()),
	},
		&registry.Device{ID: "door-1", Name: "Front Door", Type: registry.TypeSensor, Room: "Hall"},
		presenceFeeder(true),
	)

	c.HandleStateChange("door-1", map[string]any{"doorbell": true})

	select {
	case n := <-received:
		t.Fatalf("expected doorbell to respect quiet hours, got %+v", n)
	case <-time.After(300 * time.Millisecond):
	}
}

func TestAwayOnlyDeliversWhileAway(t *testing.T) {
	c, received := gatedClient(t, Preferences{
		Categories: map[string]bool{"contact": true},
		AwayOnly:   true,
	},
		contactWindow(),
		presenceFeeder(false),
	)

	c.HandleStateChange("win-1", map[string]any{"contact": true})

	select {
	case n := <-received:
		if n.Data["stateKey"] != "contact" {
			t.Fatalf("unexpected notification: %+v", n)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("expected a notification while away")
	}
}

// With no presence sensor the filter cannot know you are home, so it must not
// suppress anything: silently dropping every alert would be the worst outcome.
func TestAwayOnlyIsInertWithoutPresenceSensors(t *testing.T) {
	c, received := gatedClient(t, Preferences{
		Categories: map[string]bool{"contact": true},
		AwayOnly:   true,
	}, contactWindow())

	if c.Status().PresenceAvailable {
		t.Error("expected presence to be unavailable without a presence sensor")
	}

	c.HandleStateChange("win-1", map[string]any{"contact": true})

	select {
	case n := <-received:
		if n.Data["stateKey"] != "contact" {
			t.Fatalf("unexpected notification: %+v", n)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("expected a notification when presence is unknown")
	}
}

// A generic PIR occupancy sensor (no rssi capability, no presence_feeder
// marker, no person_id) is not a person tracker and must not be mistaken for
// one, or away-only would be driven by the wrong device.
func TestPresenceIgnoresSensorsWithoutRssi(t *testing.T) {
	c, _ := gatedClient(t, Preferences{}, &registry.Device{
		ID: "pir-1", Name: "Hall PIR", Type: registry.TypeSensor,
		Capabilities: []string{"occupancy"},
		State:        map[string]any{"occupancy": 1},
	})

	if c.Status().PresenceAvailable {
		t.Error("a PIR occupancy sensor must not count as presence")
	}
}

// A LAN presence feeder declares the presence_feeder capability without rssi,
// and must count like the BLE tracker.
func TestPresenceCountsMarkedFeederWithoutRssi(t *testing.T) {
	c, _ := gatedClient(t, Preferences{}, &registry.Device{
		ID: "lan-me", Name: "Me", Type: registry.TypeSensor,
		Capabilities: []string{"occupancy", presence.FeederCapability},
		State:        map[string]any{"occupancy": 1},
	})

	if !c.Status().PresenceAvailable {
		t.Error("a presence_feeder device must count as presence")
	}
	if home, known := c.presenceState(); !known || !home {
		t.Errorf("presenceState = (%v, %v); want (true, true)", home, known)
	}
}
