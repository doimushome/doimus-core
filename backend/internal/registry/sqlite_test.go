package registry

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

// newTestStore creates an in-memory SQLite store for testing.
func newTestStore(t *testing.T) *Store {
	t.Helper()
	db, err := sql.Open("sqlite3", ":memory:?_foreign_keys=on")
	if err != nil {
		t.Fatalf("open in-memory sqlite: %v", err)
	}
	s := &Store{db: db}
	if err := s.applyMigrations(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return s
}

func TestBackupReplacesExistingSnapshot(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "doimus.db")
	store, err := NewStore(dbPath, "")
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer store.Close()

	device := sampleDevice("backup-device")
	if err := store.SaveDevice(device); err != nil {
		t.Fatalf("SaveDevice: %v", err)
	}
	backupPath := dbPath + ".backup"
	if err := store.Backup(backupPath); err != nil {
		t.Fatalf("replace existing backup: %v", err)
	}

	if info, err := os.Stat(backupPath); err != nil {
		t.Fatalf("stat backup: %v", err)
	} else if info.Mode().Perm() != 0o600 {
		t.Fatalf("backup permissions: got %o, want 600", info.Mode().Perm())
	}

	backupDB, err := sql.Open("sqlite3", backupPath+"?mode=ro")
	if err != nil {
		t.Fatalf("open backup: %v", err)
	}
	defer backupDB.Close()
	var count int
	if err := backupDB.QueryRow(`SELECT COUNT(*) FROM devices WHERE id = ?`, device.ID).Scan(&count); err != nil {
		t.Fatalf("query backup: %v", err)
	}
	if count != 1 {
		t.Fatalf("backup does not contain latest data: device count = %d", count)
	}
}

// sampleDevice returns a valid Device for use in tests.
func sampleDevice(id string) *Device {
	return &Device{
		ID:           id,
		Name:         "Test Light",
		Type:         TypeLight,
		Room:         "Living Room",
		PluginID:     "plugin-abc",
		State:        map[string]any{"on": true, "brightness": 80},
		Capabilities: []string{"on", "brightness"},
		CreatedAt:    time.Now().UTC().Truncate(time.Second),
		UpdatedAt:    time.Now().UTC().Truncate(time.Second),
	}
}

// ─── Device CRUD ───────────────────────────────────────────────────────────────

func TestStore_SaveAndGetDevice(t *testing.T) {
	s := newTestStore(t)
	d := sampleDevice("dev-001")

	if err := s.SaveDevice(d); err != nil {
		t.Fatalf("SaveDevice: %v", err)
	}

	got, err := s.GetDeviceByID("dev-001")
	if err != nil {
		t.Fatalf("GetDeviceByID: %v", err)
	}

	if got.ID != d.ID {
		t.Errorf("ID: got %q want %q", got.ID, d.ID)
	}
	if got.Name != d.Name {
		t.Errorf("Name: got %q want %q", got.Name, d.Name)
	}
	if got.Type != d.Type {
		t.Errorf("Type: got %q want %q", got.Type, d.Type)
	}
	if got.Room != d.Room {
		t.Errorf("Room: got %q want %q", got.Room, d.Room)
	}
	if got.PluginID != d.PluginID {
		t.Errorf("PluginID: got %q want %q", got.PluginID, d.PluginID)
	}
	if len(got.Capabilities) != len(d.Capabilities) {
		t.Errorf("Capabilities length: got %d want %d", len(got.Capabilities), len(d.Capabilities))
	}
}

func TestStore_SaveAndGetDevice_PreservesExtraFields(t *testing.T) {
	s := newTestStore(t)
	d := sampleDevice("dev-extra")
	d.Extra = map[string]any{
		"consumptions": []any{1.2, 1.5},
		"voltage":      230,
	}

	if err := s.SaveDevice(d); err != nil {
		t.Fatalf("SaveDevice: %v", err)
	}

	got, err := s.GetDeviceByID("dev-extra")
	if err != nil {
		t.Fatalf("GetDeviceByID: %v", err)
	}
	if got.Extra["voltage"] != float64(230) {
		t.Fatalf("Extra[voltage]: got %v want 230", got.Extra["voltage"])
	}
	consumptions, ok := got.Extra["consumptions"].([]any)
	if !ok {
		t.Fatalf("Extra[consumptions]: got %T want []any", got.Extra["consumptions"])
	}
	if len(consumptions) != 2 {
		t.Fatalf("Extra[consumptions] length: got %d want 2", len(consumptions))
	}
}

func TestStore_SaveDevice_Upsert(t *testing.T) {
	s := newTestStore(t)
	d := sampleDevice("dev-upsert")

	if err := s.SaveDevice(d); err != nil {
		t.Fatalf("initial SaveDevice: %v", err)
	}

	// Mutate and save again — should update, not fail.
	d.Name = "Updated Light"
	d.Room = "Bedroom"
	if err := s.SaveDevice(d); err != nil {
		t.Fatalf("upsert SaveDevice: %v", err)
	}

	got, err := s.GetDeviceByID("dev-upsert")
	if err != nil {
		t.Fatalf("GetDeviceByID: %v", err)
	}
	if got.Name != "Updated Light" {
		t.Errorf("Name after upsert: got %q want %q", got.Name, "Updated Light")
	}
	if got.Room != "Bedroom" {
		t.Errorf("Room after upsert: got %q want %q", got.Room, "Bedroom")
	}
}

func TestStore_GetAllDevices(t *testing.T) {
	s := newTestStore(t)

	devices := []*Device{
		sampleDevice("dev-a"),
		sampleDevice("dev-b"),
		sampleDevice("dev-c"),
	}
	for _, d := range devices {
		if err := s.SaveDevice(d); err != nil {
			t.Fatalf("SaveDevice %s: %v", d.ID, err)
		}
	}

	all, err := s.GetAllDevices()
	if err != nil {
		t.Fatalf("GetAllDevices: %v", err)
	}
	if len(all) != 3 {
		t.Errorf("expected 3 devices, got %d", len(all))
	}
}

func TestStore_GetAllDevices_Empty(t *testing.T) {
	s := newTestStore(t)
	all, err := s.GetAllDevices()
	if err != nil {
		t.Fatalf("GetAllDevices on empty store: %v", err)
	}
	if len(all) != 0 {
		t.Errorf("expected 0 devices, got %d", len(all))
	}
}

func TestStore_GetDeviceByID_NotFound(t *testing.T) {
	s := newTestStore(t)
	_, err := s.GetDeviceByID("nonexistent")
	if err == nil {
		t.Fatal("expected error for nonexistent device, got nil")
	}
}

func TestStore_DeleteDevice(t *testing.T) {
	s := newTestStore(t)
	d := sampleDevice("dev-delete")

	if err := s.SaveDevice(d); err != nil {
		t.Fatalf("SaveDevice: %v", err)
	}
	if err := s.DeleteDevice("dev-delete"); err != nil {
		t.Fatalf("DeleteDevice: %v", err)
	}

	_, err := s.GetDeviceByID("dev-delete")
	if err == nil {
		t.Fatal("expected error after delete, got nil")
	}
}

func TestStore_DeleteDevice_NotFound(t *testing.T) {
	s := newTestStore(t)
	// Deleting a non-existent device should not return an error (no rows affected is ok).
	err := s.DeleteDevice("ghost")
	if err != nil {
		t.Errorf("unexpected error deleting non-existent device: %v", err)
	}
}

func TestStore_DeviceTimeline_CRUDAndPrune(t *testing.T) {
	s := newTestStore(t)
	d := sampleDevice("dev-timeline")
	d.State = map[string]any{}
	if err := s.SaveDevice(d); err != nil {
		t.Fatalf("SaveDevice: %v", err)
	}

	oldDelta := 2.3
	oldEvents := []DeviceTimelineEntry{
		{
			DeviceID:  d.ID,
			StateKey:  "temperature",
			EventType: TimelineEventMajorTempChange,
			OldValue:  "20.0",
			NewValue:  "22.3",
			Delta:     &oldDelta,
			ChangedAt: time.Now().Add(-26 * time.Hour),
		},
	}
	if err := s.UpdateDeviceStateWithTimeline(d.ID, map[string]any{"temperature": 22.3}, oldEvents); err != nil {
		t.Fatalf("UpdateDeviceStateWithTimeline old: %v", err)
	}

	recentEvents := []DeviceTimelineEntry{
		{
			DeviceID:  d.ID,
			StateKey:  "contact",
			EventType: TimelineEventBoolChanged,
			OldValue:  "false",
			NewValue:  "true",
			ChangedAt: time.Now(),
		},
	}
	if err := s.UpdateDeviceStateWithTimeline(d.ID, map[string]any{"contact": true}, recentEvents); err != nil {
		t.Fatalf("UpdateDeviceStateWithTimeline recent: %v", err)
	}

	entries, err := s.GetDeviceTimelineEntries(d.ID, time.Now().Add(-24*time.Hour))
	if err != nil {
		t.Fatalf("GetDeviceTimelineEntries: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected 1 entry after prune, got %d", len(entries))
	}
	if entries[0].StateKey != "contact" {
		t.Errorf("StateKey: got %q want contact", entries[0].StateKey)
	}
}

func TestStore_UpdateDeviceStateWithTimeline(t *testing.T) {
	s := newTestStore(t)
	d := sampleDevice("dev-state-timeline")
	d.State = map[string]any{"contact": false, "temperature": 20.0}
	d.Capabilities = []string{"contact", "temperature"}
	if err := s.SaveDevice(d); err != nil {
		t.Fatalf("SaveDevice: %v", err)
	}

	delta := 1.8
	events := []DeviceTimelineEntry{
		{
			DeviceID:  d.ID,
			StateKey:  "contact",
			EventType: TimelineEventBoolChanged,
			OldValue:  "false",
			NewValue:  "true",
			ChangedAt: time.Now(),
		},
		{
			DeviceID:  d.ID,
			StateKey:  "temperature",
			EventType: TimelineEventMajorTempChange,
			OldValue:  "20",
			NewValue:  "21.8",
			Delta:     &delta,
			ChangedAt: time.Now(),
		},
	}
	newState := map[string]any{"contact": true, "temperature": 21.8}
	if err := s.UpdateDeviceStateWithTimeline(d.ID, newState, events); err != nil {
		t.Fatalf("UpdateDeviceStateWithTimeline: %v", err)
	}

	got, err := s.GetDeviceByID(d.ID)
	if err != nil {
		t.Fatalf("GetDeviceByID: %v", err)
	}
	if got.State["contact"] != true {
		t.Errorf("contact: got %v want true", got.State["contact"])
	}

	entries, err := s.GetDeviceTimelineEntries(d.ID, time.Now().Add(-24*time.Hour))
	if err != nil {
		t.Fatalf("GetDeviceTimelineEntries: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("expected 2 timeline entries, got %d", len(entries))
	}
}

// ─── Device state JSON round-trip ─────────────────────────────────────────────

func TestStore_DeviceState_JSONRoundTrip(t *testing.T) {
	s := newTestStore(t)
	d := &Device{
		ID:           "dev-json",
		Name:         "Thermostat",
		Type:         TypeThermostat,
		Room:         "Hall",
		PluginID:     "",
		State:        map[string]any{"temperature": 21.5, "target_temp": 22.0},
		Capabilities: []string{"temperature", "target_temp"},
		CreatedAt:    time.Now().UTC(),
		UpdatedAt:    time.Now().UTC(),
	}
	if err := s.SaveDevice(d); err != nil {
		t.Fatalf("SaveDevice: %v", err)
	}
	got, err := s.GetDeviceByID("dev-json")
	if err != nil {
		t.Fatalf("GetDeviceByID: %v", err)
	}
	// JSON numbers deserialise as float64.
	if temp, ok := got.State["temperature"].(float64); !ok || temp != 21.5 {
		t.Errorf("State[temperature]: got %v want 21.5", got.State["temperature"])
	}
}

// ─── Automation CRUD ──────────────────────────────────────────────────────────

func sampleAutomationRow(id string) AutomationRow {
	return AutomationRow{
		ID:        id,
		Name:      "Motion Light",
		Enabled:   true,
		Data:      `{"id":"` + id + `","name":"Motion Light","enabled":true,"trigger":{"type":"device_state","device_id":"sensor-1","state_key":"motion","state_val":true},"conditions":[],"actions":[]}`,
		CreatedAt: time.Now().UTC().Truncate(time.Second),
	}
}

// automationRowByID reads a single automation back through the batch reader;
// the store exposes no single-row getter.
func automationRowByID(t *testing.T, s *Store, id string) *AutomationRow {
	t.Helper()
	rows, err := s.GetAllAutomationRows()
	if err != nil {
		t.Fatalf("GetAllAutomationRows: %v", err)
	}
	for i := range rows {
		if rows[i].ID == id {
			return &rows[i]
		}
	}
	return nil
}

func TestStore_SaveAndGetAutomationRow(t *testing.T) {
	s := newTestStore(t)
	row := sampleAutomationRow("auto-001")

	if err := s.SaveAutomationRow(row); err != nil {
		t.Fatalf("SaveAutomationRow: %v", err)
	}

	got := automationRowByID(t, s, "auto-001")
	if got == nil {
		t.Fatal("automation row not found after save")
	}
	if got.Name != row.Name {
		t.Errorf("Name: got %q want %q", got.Name, row.Name)
	}
	if got.Enabled != row.Enabled {
		t.Errorf("Enabled: got %v want %v", got.Enabled, row.Enabled)
	}
}

func TestStore_GetAllAutomationRows(t *testing.T) {
	s := newTestStore(t)
	for _, id := range []string{"auto-1", "auto-2", "auto-3"} {
		if err := s.SaveAutomationRow(sampleAutomationRow(id)); err != nil {
			t.Fatalf("SaveAutomationRow %s: %v", id, err)
		}
	}

	rows, err := s.GetAllAutomationRows()
	if err != nil {
		t.Fatalf("GetAllAutomationRows: %v", err)
	}
	if len(rows) != 3 {
		t.Errorf("expected 3 rows, got %d", len(rows))
	}
}

func TestStore_AutomationRow_Upsert(t *testing.T) {
	s := newTestStore(t)
	row := sampleAutomationRow("auto-upsert")
	if err := s.SaveAutomationRow(row); err != nil {
		t.Fatalf("initial save: %v", err)
	}

	row.Name = "Updated Rule"
	if err := s.SaveAutomationRow(row); err != nil {
		t.Fatalf("upsert save: %v", err)
	}

	got := automationRowByID(t, s, "auto-upsert")
	if got == nil {
		t.Fatal("automation row not found after upsert")
	}
	if got.Name != "Updated Rule" {
		t.Errorf("Name after upsert: got %q want %q", got.Name, "Updated Rule")
	}
}

func TestStore_DeleteAutomation(t *testing.T) {
	s := newTestStore(t)
	row := sampleAutomationRow("auto-del")
	if err := s.SaveAutomationRow(row); err != nil {
		t.Fatalf("SaveAutomationRow: %v", err)
	}
	if err := s.DeleteAutomation("auto-del"); err != nil {
		t.Fatalf("DeleteAutomation: %v", err)
	}
	if row := automationRowByID(t, s, "auto-del"); row != nil {
		t.Fatal("expected automation row to be gone after delete")
	}
}

func TestStore_SetAutomationEnabled(t *testing.T) {
	s := newTestStore(t)
	row := sampleAutomationRow("auto-toggle")
	row.Enabled = true
	if err := s.SaveAutomationRow(row); err != nil {
		t.Fatalf("SaveAutomationRow: %v", err)
	}

	if err := s.SetAutomationEnabled("auto-toggle", false); err != nil {
		t.Fatalf("SetAutomationEnabled: %v", err)
	}

	got := automationRowByID(t, s, "auto-toggle")
	if got == nil {
		t.Fatal("automation row not found after toggle")
	}
	if got.Enabled {
		t.Error("expected Enabled=false after toggle, got true")
	}
}

// ─── Plugin CRUD ──────────────────────────────────────────────────────────────

func samplePluginRow(id string) PluginRow {
	return PluginRow{
		ID:           id,
		PackageName:  "doimus-fake",
		DisplayName:  "Fake Plugin",
		Version:      "1.0.0",
		Status:       "stopped",
		Enabled:      true,
		Config:       `{}`,
		ErrorMessage: "",
		CreatedAt:    time.Now().UTC().Truncate(time.Second),
	}
}

func TestStore_SaveAndGetPluginRow(t *testing.T) {
	s := newTestStore(t)
	row := samplePluginRow("plugin-001")
	if err := s.SavePluginRow(row); err != nil {
		t.Fatalf("SavePluginRow: %v", err)
	}
	got, err := s.GetPluginRow("plugin-001")
	if err != nil {
		t.Fatalf("GetPluginRow: %v", err)
	}
	if got.PackageName != row.PackageName {
		t.Errorf("PackageName: got %q want %q", got.PackageName, row.PackageName)
	}
	if got.Status != row.Status {
		t.Errorf("Status: got %q want %q", got.Status, row.Status)
	}
}

func TestStore_GetAllPluginRows(t *testing.T) {
	s := newTestStore(t)
	for _, id := range []string{"p1", "p2"} {
		if err := s.SavePluginRow(samplePluginRow(id)); err != nil {
			t.Fatalf("SavePluginRow %s: %v", id, err)
		}
	}
	rows, err := s.GetAllPluginRows()
	if err != nil {
		t.Fatalf("GetAllPluginRows: %v", err)
	}
	if len(rows) != 2 {
		t.Errorf("expected 2 rows, got %d", len(rows))
	}
}

func TestStore_DeletePlugin(t *testing.T) {
	s := newTestStore(t)
	row := samplePluginRow("plugin-del")
	if err := s.SavePluginRow(row); err != nil {
		t.Fatalf("SavePluginRow: %v", err)
	}
	if err := s.DeletePlugin("plugin-del"); err != nil {
		t.Fatalf("DeletePlugin: %v", err)
	}
	_, err := s.GetPluginRow("plugin-del")
	if err == nil {
		t.Fatal("expected error after delete, got nil")
	}
}

func TestStore_SetPluginStatus(t *testing.T) {
	s := newTestStore(t)
	row := samplePluginRow("plugin-status")
	if err := s.SavePluginRow(row); err != nil {
		t.Fatalf("SavePluginRow: %v", err)
	}
	if err := s.SetPluginStatus("plugin-status", "running", ""); err != nil {
		t.Fatalf("SetPluginStatus: %v", err)
	}
	got, err := s.GetPluginRow("plugin-status")
	if err != nil {
		t.Fatalf("GetPluginRow: %v", err)
	}
	if got.Status != "running" {
		t.Errorf("Status: got %q want %q", got.Status, "running")
	}
}

func TestStore_SetPluginStatus_WithError(t *testing.T) {
	s := newTestStore(t)
	row := samplePluginRow("plugin-err")
	if err := s.SavePluginRow(row); err != nil {
		t.Fatalf("SavePluginRow: %v", err)
	}
	if err := s.SetPluginStatus("plugin-err", "error", "node crash"); err != nil {
		t.Fatalf("SetPluginStatus: %v", err)
	}
	got, err := s.GetPluginRow("plugin-err")
	if err != nil {
		t.Fatalf("GetPluginRow: %v", err)
	}
	if got.ErrorMessage != "node crash" {
		t.Errorf("ErrorMessage: got %q want %q", got.ErrorMessage, "node crash")
	}
}

func TestStore_SetPluginEnabled(t *testing.T) {
	s := newTestStore(t)
	row := samplePluginRow("plugin-enabled")
	if err := s.SavePluginRow(row); err != nil {
		t.Fatalf("SavePluginRow: %v", err)
	}

	got, err := s.GetPluginRow("plugin-enabled")
	if err != nil {
		t.Fatalf("GetPluginRow: %v", err)
	}
	if !got.Enabled {
		t.Errorf("Enabled default: got false, want true")
	}

	if err := s.SetPluginEnabled("plugin-enabled", false); err != nil {
		t.Fatalf("SetPluginEnabled(false): %v", err)
	}
	got, err = s.GetPluginRow("plugin-enabled")
	if err != nil {
		t.Fatalf("GetPluginRow: %v", err)
	}
	if got.Enabled {
		t.Errorf("Enabled after disable: got true, want false")
	}

	if err := s.SetPluginEnabled("plugin-enabled", true); err != nil {
		t.Fatalf("SetPluginEnabled(true): %v", err)
	}
	got, err = s.GetPluginRow("plugin-enabled")
	if err != nil {
		t.Fatalf("GetPluginRow: %v", err)
	}
	if !got.Enabled {
		t.Errorf("Enabled after enable: got false, want true")
	}
}

// ─── Hub ID ─────────────────────────────────────────────────────────────

func TestStore_GetOrCreateHubID(t *testing.T) {
	s := newTestStore(t)
	s.secret = "test-secret"

	id1, err := s.GetOrCreateHubID()
	if err != nil {
		t.Fatalf("GetOrCreateHubID (first): %v", err)
	}
	if len(id1) != 12 {
		t.Errorf("hub id length: got %d, want 12", len(id1))
	}

	id2, err := s.GetOrCreateHubID()
	if err != nil {
		t.Fatalf("GetOrCreateHubID (second): %v", err)
	}
	if id2 != id1 {
		t.Errorf("hub id not stable: got %q, want %q", id2, id1)
	}
}

// ─── Migrations ─────────────────────────────────────────────────────────

// TestMigrate_ReconcilesLegacyPluginsSchema reproduces a database created before
// the plugin permissions feature, where 001_initial's CREATE TABLE IF NOT EXISTS
// is a no-op and the permissions column is never added.
func TestMigrate_ReconcilesLegacyPluginsSchema(t *testing.T) {
	db, err := sql.Open("sqlite3", ":memory:?_foreign_keys=on")
	if err != nil {
		t.Fatalf("open in-memory sqlite: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	if _, err := db.Exec(`CREATE TABLE plugins (
		id              TEXT PRIMARY KEY,
		package_name    TEXT NOT NULL,
		display_name    TEXT NOT NULL,
		version         TEXT NOT NULL DEFAULT '',
		source          TEXT NOT NULL DEFAULT 'git',
		status          TEXT NOT NULL DEFAULT 'stopped',
		enabled         INTEGER NOT NULL DEFAULT 1,
		config          TEXT NOT NULL DEFAULT '{}',
		error_message   TEXT NOT NULL DEFAULT '',
		restart_count   INTEGER NOT NULL DEFAULT 0,
		integrity_hash  TEXT NOT NULL DEFAULT '',
		repository      TEXT NOT NULL DEFAULT '',
		warning_code    TEXT NOT NULL DEFAULT '',
		warning_message TEXT NOT NULL DEFAULT '',
		created_at      DATETIME NOT NULL
	)`); err != nil {
		t.Fatalf("create legacy plugins table: %v", err)
	}

	s := &Store{db: db}
	if err := s.applyMigrations(); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	ok, err := s.hasColumn("plugins", "permissions")
	if err != nil {
		t.Fatalf("hasColumn: %v", err)
	}
	if !ok {
		t.Fatal("permissions column missing after migrate")
	}

	if _, err := s.GetAllPluginRows(); err != nil {
		t.Fatalf("GetAllPluginRows: %v", err)
	}
}

// TestMigrate_IsIdempotentOnFreshSchema ensures the reconciliation migration does
// not fail with "duplicate column name" on a database where 001_initial already
// created every column.
func TestMigrate_IsIdempotentOnFreshSchema(t *testing.T) {
	s := newTestStore(t)

	if err := s.applyMigrations(); err != nil {
		t.Fatalf("second migrate: %v", err)
	}
	ok, err := s.hasColumn("plugins", "permissions")
	if err != nil || !ok {
		t.Fatalf("permissions column missing (ok=%v err=%v)", ok, err)
	}
}
