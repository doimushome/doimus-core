package registry

import (
	"database/sql"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

func TestPluginForcedChangesAreAttributed(t *testing.T) {
	reg := newTestRegistry(t)
	d := &Device{
		ID:           "light-1",
		Name:         "Test Light",
		Type:         TypeLight,
		PluginID:     "hue",
		State:        map[string]any{"on": true, "brightness": 40, "color_temp": 3000},
		Capabilities: []string{"on", "brightness", "color_temp"},
		CreatedAt:    time.Now().Add(-15 * time.Second),
	}
	if err := reg.Save(d); err != nil {
		t.Fatal(err)
	}

	// An ordinary state write to a key with no activity rule stays unrecorded.
	if _, err := reg.UpdateState("light-1", map[string]any{"brightness": 45}); err != nil {
		t.Fatal(err)
	}
	own, err := reg.GetTimeline("light-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(own) != 0 {
		t.Fatalf("ordinary brightness write created %d timeline entries", len(own))
	}

	if _, err := reg.UpdateStateWithSource("light-1", map[string]any{
		"brightness": 60, "color_temp": 4000,
	}, "adaptive-lighting"); err != nil {
		t.Fatal(err)
	}

	entries, err := reg.GetPluginTimeline("adaptive-lighting")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("plugin activity: got %d entries, want 2", len(entries))
	}
	for _, e := range entries {
		if e.SourcePluginID != "adaptive-lighting" {
			t.Errorf("source_plugin_id = %q", e.SourcePluginID)
		}
		if e.DeviceID != "light-1" || e.DeviceName != "Test Light" {
			t.Errorf("target = %q / %q, want light-1 / Test Light", e.DeviceID, e.DeviceName)
		}
		if e.EventType != TimelineEventValueChanged {
			t.Errorf("event type = %q, want value_changed", e.EventType)
		}
		switch e.StateKey {
		case "brightness":
			if e.OldValue != "45" || e.NewValue != "60" {
				t.Errorf("brightness = %q → %q", e.OldValue, e.NewValue)
			}
		case "color_temp":
			if e.OldValue != "3000" || e.NewValue != "4000" {
				t.Errorf("color_temp = %q → %q", e.OldValue, e.NewValue)
			}
		default:
			t.Errorf("unexpected state key %q", e.StateKey)
		}
	}

	other, err := reg.GetPluginTimeline("hue")
	if err != nil {
		t.Fatal(err)
	}
	if len(other) != 0 {
		t.Fatalf("owning plugin got %d attributed entries", len(other))
	}
}

func TestPluginActivitySkipsIdenticalValues(t *testing.T) {
	reg := newTestRegistry(t)
	d := &Device{
		ID:        "light-2",
		Name:      "Second Light",
		Type:      TypeLight,
		PluginID:  "hue",
		State:     map[string]any{"brightness": 50},
		CreatedAt: time.Now().Add(-15 * time.Second),
	}
	if err := reg.Save(d); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if _, err := reg.UpdateStateWithSource("light-2", map[string]any{"brightness": 55}, "intelligence"); err != nil {
			t.Fatal(err)
		}
	}
	entries, err := reg.GetPluginTimeline("intelligence")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("got %d entries for a repeated identical value, want 1", len(entries))
	}
}

func TestMigration007AddsSourceColumnToLegacyTimeline(t *testing.T) {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`
		CREATE TABLE schema_migrations (id TEXT PRIMARY KEY, name TEXT NOT NULL, applied_at DATETIME NOT NULL);
		CREATE TABLE device_state_timeline (
			id INTEGER PRIMARY KEY AUTOINCREMENT, device_id TEXT NOT NULL, state_key TEXT NOT NULL,
			event_type TEXT NOT NULL, old_value TEXT NOT NULL, new_value TEXT NOT NULL,
			delta REAL, image_key TEXT NOT NULL DEFAULT '', changed_at DATETIME NOT NULL
		);
	`); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 6; i++ {
		if _, err := db.Exec(`INSERT INTO schema_migrations (id, name, applied_at) VALUES (?, 'legacy', CURRENT_TIMESTAMP)`,
			[]string{"", "001_initial", "002_x", "003_legacy_schema_reconcile", "004_refresh_tokens", "005_energy_reset_pending", "006_rooms"}[i]); err != nil {
			t.Fatal(err)
		}
	}
	s := &Store{db: db}
	if err := s.applyMigrations(); err != nil {
		t.Fatalf("apply 007 on legacy schema: %v", err)
	}
	has, err := s.hasColumn("device_state_timeline", "source_plugin_id")
	if err != nil || !has {
		t.Fatalf("source_plugin_id present = %v, err = %v", has, err)
	}
}
