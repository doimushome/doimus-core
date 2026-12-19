package entitlement

import (
	"testing"
	"time"

	"github.com/doimus/backend/internal/registry"
)

func TestRecordUnlimited(t *testing.T) {
	now := time.Date(2027, 1, 15, 12, 0, 0, 0, time.UTC)
	past := now.Add(-24 * time.Hour)
	future := now.Add(24 * time.Hour)
	withinGrace := now.Add(-3 * 24 * time.Hour)
	pastGrace := now.Add(-8 * 24 * time.Hour)

	cases := []struct {
		name string
		rec  Record
		want bool
	}{
		{"no record", Record{}, false},
		{"lifetime active", Record{Status: "active", Lifetime: true}, true},
		{"lifetime inactive", Record{Status: "canceled", Lifetime: true}, false},
		{"active without expiry", Record{Status: "active"}, true},
		{"active future expiry", Record{Status: "active", ExpiresAt: future}, true},
		{"active past expiry within grace", Record{Status: "active", ExpiresAt: past}, true},
		{"active past grace", Record{Status: "active", ExpiresAt: pastGrace}, false},
		{"canceled but paid through", Record{Status: "canceled", ExpiresAt: future}, true},
		{"canceled after paid-through within grace", Record{Status: "canceled", ExpiresAt: withinGrace}, true},
		{"expired within grace", Record{Status: "expired", ExpiresAt: past}, true},
		{"expired past grace", Record{Status: "expired", ExpiresAt: pastGrace}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.rec.Unlimited(now); got != tc.want {
				t.Fatalf("Unlimited() = %v, want %v (record %+v)", got, tc.want, tc.rec)
			}
		})
	}
}

func TestIsRealAccessory(t *testing.T) {
	cases := []struct {
		name   string
		device *registry.Device
		want   bool
	}{
		{"plugin accessory", &registry.Device{ID: "lamp", PluginID: "doimus-hue"}, true},
		{"hub-owned service", &registry.Device{ID: "weather-core"}, false},
		{"virtual processor card", &registry.Device{ID: "proc", PluginID: "doimus-adaptive-lighting", Metadata: map[string]any{"virtual": true}}, false},
		{"intelligence card", &registry.Device{ID: "proc", PluginID: "doimus-alarmo", Metadata: map[string]any{"kind": "intelligence"}}, false},
		{"hidden accessory still counts", &registry.Device{ID: "lamp", PluginID: "doimus-hue", Metadata: map[string]any{"hidden": true}}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsRealAccessory(tc.device); got != tc.want {
				t.Fatalf("IsRealAccessory() = %v, want %v", got, tc.want)
			}
		})
	}
}

// realDevices builds n plugin-owned accessories with increasing creation times.
func realDevices(n int) []*registry.Device {
	base := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	devices := make([]*registry.Device, 0, n)
	for i := 0; i < n; i++ {
		devices = append(devices, &registry.Device{
			ID:        string(rune('a'+i)) + "-accessory",
			PluginID:  "doimus-hue",
			CreatedAt: base.Add(time.Duration(i) * time.Minute),
		})
	}
	return devices
}

func TestUsageCountsRealAccessoriesAndOverLimit(t *testing.T) {
	store := &Store{}
	devices := realDevices(FreeAccessoryLimit + 2)
	devices = append(devices,
		&registry.Device{ID: "weather-core"},
		&registry.Device{ID: "processor", PluginID: "doimus-adaptive-lighting", Metadata: map[string]any{"virtual": true}},
		&registry.Device{ID: "intel", PluginID: "doimus-alarmo", Metadata: map[string]any{"kind": "intelligence"}},
	)
	store.Reconcile(devices)

	used, over := Usage(devices)
	if used != FreeAccessoryLimit+2 {
		t.Fatalf("used = %d, want %d", used, FreeAccessoryLimit+2)
	}
	if over != 2 {
		t.Fatalf("over = %d, want 2", over)
	}

	status := store.StatusFor(devices, time.Now())
	if status.Used != FreeAccessoryLimit+2 || status.OverLimit != 2 || status.FreeLimit != FreeAccessoryLimit {
		t.Fatalf("status = %+v", status)
	}
}

func TestReconcileFlagsBeyondFreeLimit(t *testing.T) {
	store := &Store{}
	devices := realDevices(FreeAccessoryLimit + 2)
	// Services and processor cards never count against the allowance, even
	// though they are part of the same device set.
	devices = append(devices,
		&registry.Device{ID: "weather-core"},
		&registry.Device{ID: "processor", PluginID: "doimus-adaptive-lighting", Metadata: map[string]any{"virtual": true}},
	)

	changed := store.Reconcile(devices)
	if len(changed) != 2 {
		t.Fatalf("changed = %d, want 2", len(changed))
	}
	for i, d := range devices[:FreeAccessoryLimit] {
		if OverLimit(d) {
			t.Fatalf("accessory %d within the allowance is over-limit", i)
		}
	}
	for i := FreeAccessoryLimit; i < FreeAccessoryLimit+2; i++ {
		if !OverLimit(devices[i]) {
			t.Fatalf("accessory %d beyond the allowance is not over-limit", i)
		}
	}
	if OverLimit(devices[len(devices)-1]) {
		t.Fatal("virtual processor card must never be flagged")
	}

	// Idempotent: a second pass changes nothing.
	if again := store.Reconcile(devices); len(again) != 0 {
		t.Fatalf("second reconcile changed %d devices, want 0", len(again))
	}
}

func TestReconcileClearsWhenUnlocked(t *testing.T) {
	store := &Store{}
	devices := realDevices(FreeAccessoryLimit + 3)
	if changed := store.Reconcile(devices); len(changed) != 3 {
		t.Fatalf("initial reconcile changed %d, want 3", len(changed))
	}

	if err := store.Set(Record{Status: "active", Lifetime: true}); err != nil {
		t.Fatalf("Set: %v", err)
	}
	changed := store.Reconcile(devices)
	if len(changed) != 3 {
		t.Fatalf("unlock reconcile changed %d, want 3", len(changed))
	}
	for i, d := range devices {
		if OverLimit(d) {
			t.Fatalf("device %d still over-limit after unlock", i)
		}
	}
}

func TestReconcileReappliesAfterExpiry(t *testing.T) {
	store := &Store{}
	devices := realDevices(FreeAccessoryLimit + 1)

	// An expired subscription keeps the cap in place.
	if err := store.Set(Record{Status: "expired", ExpiresAt: time.Now().Add(-30 * 24 * time.Hour)}); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if changed := store.Reconcile(devices); len(changed) != 1 {
		t.Fatalf("changed = %d, want 1", len(changed))
	}
	if !OverLimit(devices[FreeAccessoryLimit]) {
		t.Fatal("accessory beyond the allowance should be read-only after expiry")
	}
}

func TestStorePersistsRecord(t *testing.T) {
	regStore, err := registry.NewStore(":memory:", "")
	if err != nil {
		t.Fatalf("registry.NewStore: %v", err)
	}

	store := New(regStore)
	want := Record{Source: "apple", ProductID: "doimus.monthly", Status: "active", ExpiresAt: time.Now().Add(30 * 24 * time.Hour).UTC().Truncate(time.Second)}
	if err := store.Set(want); err != nil {
		t.Fatalf("Set: %v", err)
	}

	reloaded := New(regStore)
	got := reloaded.Record()
	if got.Source != want.Source || got.ProductID != want.ProductID || got.Status != want.Status || got.Lifetime != want.Lifetime {
		t.Fatalf("reloaded record = %+v, want %+v", got, want)
	}
	if !got.ExpiresAt.Equal(want.ExpiresAt) {
		t.Fatalf("reloaded expiry = %v, want %v", got.ExpiresAt, want.ExpiresAt)
	}
	if !reloaded.Unlimited(time.Now()) {
		t.Fatal("reloaded active record should unlock the hub")
	}
}

func TestStoreWithoutEncryptionStillWorks(t *testing.T) {
	// A nil backing store keeps the record in memory — used by tests and dev.
	store := New(nil)
	if store.Unlimited(time.Now()) {
		t.Fatal("empty record must not unlock")
	}
	if err := store.Set(Record{Status: "active", Lifetime: true}); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if !store.Unlimited(time.Now()) {
		t.Fatal("lifetime record should unlock")
	}
}
