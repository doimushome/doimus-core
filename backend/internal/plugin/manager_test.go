package plugin

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/doimus/backend/internal/automation"
	"github.com/doimus/backend/internal/registry"
)

func newTestStore(t *testing.T) *registry.Store {
	t.Helper()
	store, err := registry.NewStore(":memory:", "test-secret")
	if err != nil {
		t.Fatalf("registry.NewStore: %v", err)
	}
	return store
}

func mustMarshal(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	return string(b)
}

func getPluginRows(t *testing.T, store *registry.Store) []registry.PluginRow {
	t.Helper()
	rows, err := store.GetAllPluginRows()
	if err != nil {
		t.Fatalf("GetAllPluginRows: %v", err)
	}
	return rows
}

// ─── mock automation.EventBroadcaster ─────────────────────────────────────────

type mockHub struct{}

func (mockHub) Broadcast(_ string, _ any) {}

// countingHub records every Broadcast call so tests can assert
// that a no-op update was suppressed.
type countingHub struct {
	deviceUpdates int
	mu            sync.Mutex
}

func (c *countingHub) Broadcast(_ string, _ any) {
	c.mu.Lock()
	c.deviceUpdates++
	c.mu.Unlock()
}

func (c *countingHub) deviceUpdateCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.deviceUpdates
}

// ─── TestUpdateConfig ─────────────────────────────────────────────────────────

func TestUpdateConfig(t *testing.T) {
	const pluginID = "test-plugin-id"

	store := newTestStore(t)
	reg, err := registry.NewRegistry(store)
	if err != nil {
		t.Fatalf("new registry: %v", err)
	}

	m := &Manager{
		plugins:    make(map[string]*Plugin),
		sandboxes:  make(map[string]*Sandbox),
		store:      store,
		reg:        reg,
		hub:        mockHub{},
		nodePath:   "node",
		installDir: "/tmp",
		log:        slog.New(slog.DiscardHandler),
	}

	initialCfg := map[string]any{"port": "/dev/ttyUSB1"}
	if err := m.store.SavePluginRow(registry.PluginRow{
		ID:          pluginID,
		PackageName: "doimus-test",
		DisplayName: "Test Plugin",
		Version:     "1.0.0",
		Status:      "stopped",
		Config:      mustMarshal(t, initialCfg),
		CreatedAt:   time.Now(),
	}); err != nil {
		t.Fatalf("SavePluginRow: %v", err)
	}

	m.plugins[pluginID] = &Plugin{
		ID:          pluginID,
		PackageName: "doimus-test",
		DisplayName: "Test Plugin",
		Version:     "1.0.0",
		Status:      "stopped",
		Config:      initialCfg,
	}

	newCfg := map[string]any{"port": "/dev/ttyUSB0"}
	updated, err := m.UpdateConfig(pluginID, newCfg)
	if err != nil {
		t.Fatalf("UpdateConfig returned error: %v", err)
	}

	if updated.Config["port"] != "/dev/ttyUSB0" {
		t.Errorf("returned plugin config port = %v; want /dev/ttyUSB0", updated.Config["port"])
	}

	m.mu.RLock()
	inMem := m.plugins[pluginID]
	m.mu.RUnlock()
	if inMem.Config["port"] != "/dev/ttyUSB0" {
		t.Errorf("in-memory plugin config port = %v; want /dev/ttyUSB0", inMem.Config["port"])
	}

	// Verify persistence.
	saved, err := store.GetPluginRow(pluginID)
	if err != nil {
		t.Fatalf("GetPluginRow: %v", err)
	}
	var persisted map[string]any
	if err := json.Unmarshal([]byte(saved.Config), &persisted); err != nil {
		t.Fatalf("persisted config is invalid JSON: %v", err)
	}
	if persisted["port"] != "/dev/ttyUSB0" {
		t.Errorf("persisted config port = %v; want /dev/ttyUSB0", persisted["port"])
	}
}

func TestRuntimeConfigInjectsHubCoordinates(t *testing.T) {
	store := newTestStore(t)
	if err := store.SetHubCoordinates(45.4642, 9.19); err != nil {
		t.Fatalf("SetHubCoordinates: %v", err)
	}
	m := &Manager{store: store, log: slog.New(slog.DiscardHandler)}

	cfg := map[string]any{"min_kelvin": 2700}
	runtimeCfg := m.runtimeConfig(cfg)
	if runtimeCfg["hub_latitude"] != 45.4642 || runtimeCfg["hub_longitude"] != 9.19 {
		t.Errorf("runtime config coordinates = %v / %v; want 45.4642 / 9.19",
			runtimeCfg["hub_latitude"], runtimeCfg["hub_longitude"])
	}
	if runtimeCfg["min_kelvin"] != 2700 {
		t.Errorf("runtime config lost the plugin's own setting: %v", runtimeCfg)
	}
	if _, injected := cfg["hub_latitude"]; injected {
		t.Error("injection mutated the plugin's stored config map")
	}
}

// ─── TestSetEnabled ───────────────────────────────────────────────────────────

func TestSetEnabledLifecycle(t *testing.T) {
	const pluginID = "test-enabled-id"

	store := newTestStore(t)
	reg, err := registry.NewRegistry(store)
	if err != nil {
		t.Fatalf("new registry: %v", err)
	}

	installDir := t.TempDir()
	pluginDir := filepath.Join(installDir, "doimus-enabled")
	if err := os.MkdirAll(pluginDir, 0o755); err != nil {
		t.Fatalf("mkdir plugin dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, "package.json"),
		[]byte(`{"name":"doimus-enabled","version":"1.0.0","main":"index.js"}`), 0o644); err != nil {
		t.Fatalf("write package.json: %v", err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, "index.js"),
		[]byte(`module.exports = { start() {}, stop() {} };`), 0o644); err != nil {
		t.Fatalf("write index.js: %v", err)
	}

	m := &Manager{
		plugins:    make(map[string]*Plugin),
		sandboxes:  make(map[string]*Sandbox),
		store:      store,
		reg:        reg,
		hub:        mockHub{},
		nodePath:   "node",
		installDir: installDir,
		log:        slog.New(slog.DiscardHandler),
	}
	t.Cleanup(func() {
		m.mu.Lock()
		for id, sb := range m.sandboxes {
			sb.Stop()
			delete(m.sandboxes, id)
		}
		m.mu.Unlock()
	})

	row := registry.PluginRow{
		ID:          pluginID,
		PackageName: "doimus-enabled",
		DisplayName: "Enabled Plugin",
		Version:     "1.0.0",
		Status:      "stopped",
		Enabled:     true,
		Config:      "{}",
		CreatedAt:   time.Now(),
	}
	if err := store.SavePluginRow(row); err != nil {
		t.Fatalf("SavePluginRow: %v", err)
	}

	m.plugins[pluginID] = &Plugin{
		ID:          pluginID,
		PackageName: row.PackageName,
		DisplayName: row.DisplayName,
		Version:     row.Version,
		Status:      "stopped",
		Enabled:     true,
		Config:      map[string]any{},
	}

	// Disable — should mark disabled and persist.
	p, err := m.SetEnabled(pluginID, false)
	if err != nil {
		t.Fatalf("SetEnabled(false) returned error: %v", err)
	}
	if p.Enabled {
		t.Errorf("plugin should be disabled after SetEnabled(false)")
	}
	m.mu.RLock()
	rowStatus := m.plugins[pluginID].Status
	m.mu.RUnlock()
	if rowStatus != "stopped" {
		t.Errorf("plugin status after disable = %q; want stopped", rowStatus)
	}
	saved, err := store.GetPluginRow(pluginID)
	if err != nil {
		t.Fatalf("GetPluginRow: %v", err)
	}
	if saved.Enabled {
		t.Errorf("persisted Enabled should be false after disable")
	}

	// Enable — should mark enabled and persist.
	p, err = m.SetEnabled(pluginID, true)
	if err != nil {
		t.Fatalf("SetEnabled(true) returned error: %v", err)
	}
	if !p.Enabled {
		t.Errorf("plugin should be enabled after SetEnabled(true)")
	}
	saved, err = store.GetPluginRow(pluginID)
	if err != nil {
		t.Fatalf("GetPluginRow: %v", err)
	}
	if !saved.Enabled {
		t.Errorf("persisted Enabled should be true after enable")
	}

	// Idempotent — same value returns same state without error.
	p, err = m.SetEnabled(pluginID, true)
	if err != nil {
		t.Fatalf("SetEnabled(true) idempotent returned error: %v", err)
	}
	if !p.Enabled {
		t.Errorf("plugin should remain enabled")
	}
}

func TestRestartRunningSkipsDisabled(t *testing.T) {
	const (
		enabledID  = "test-enabled-run"
		disabledID = "test-disabled-run"
	)

	store := newTestStore(t)
	reg, err := registry.NewRegistry(store)
	if err != nil {
		t.Fatalf("new registry: %v", err)
	}

	m := &Manager{
		plugins:    make(map[string]*Plugin),
		sandboxes:  make(map[string]*Sandbox),
		store:      store,
		reg:        reg,
		hub:        mockHub{},
		nodePath:   "node",
		installDir: "/tmp",
		log:        slog.New(slog.DiscardHandler),
	}

	m.plugins[enabledID] = &Plugin{
		ID:          enabledID,
		PackageName: "enabled-pkg",
		DisplayName: "Enabled",
		Status:      "stopped",
		Enabled:     true,
		Config:      map[string]any{},
	}
	m.plugins[disabledID] = &Plugin{
		ID:          disabledID,
		PackageName: "disabled-pkg",
		DisplayName: "Disabled",
		Status:      "stopped",
		Enabled:     false,
		Config:      map[string]any{},
	}

	// RestartRunning should never start the disabled plugin — its sandbox map
	// must stay empty. The enabled plugin may or may not have a sandbox
	// depending on whether node starts, so we only assert the disabled one.
	m.RestartRunning()

	m.mu.RLock()
	_, hasEnabledSandbox := m.sandboxes[enabledID]
	_, hasDisabledSandbox := m.sandboxes[disabledID]
	m.mu.RUnlock()

	if hasDisabledSandbox {
		t.Errorf("disabled plugin should not have a sandbox after RestartRunning")
	}
	_ = hasEnabledSandbox
}

// A plugin whose files are gone can never start, so RestartRunning drops it
// instead of failing on every boot (e.g. a retired plugin still registered).
func TestRestartRunningRemovesPluginWithMissingDir(t *testing.T) {
	installDir := t.TempDir()
	m := testManagerWithInstallDir(t, installDir)

	const id = "test-missing-dir"
	m.plugins[id] = &Plugin{
		ID:          id,
		PackageName: "doimus-gone",
		DisplayName: "Gone",
		Status:      "stopped",
		Enabled:     true,
		Config:      map[string]any{},
	}

	m.RestartRunning()

	m.mu.RLock()
	_, stillRegistered := m.plugins[id]
	m.mu.RUnlock()
	if stillRegistered {
		t.Fatalf("plugin with missing install dir should have been removed")
	}

	rows, err := m.store.GetAllPluginRows()
	if err != nil {
		t.Fatalf("GetAllPluginRows: %v", err)
	}
	for _, r := range rows {
		if r.ID == id {
			t.Fatalf("plugin row should be deleted, still present: %+v", r)
		}
	}
}

// A plugin directory no row owns (a restore copies the source hub's whole
// plugins dir) is never run, so the boot sweep removes it; registered plugin
// dirs and non-plugin dirs are left alone.
func TestRestartRunningPrunesOrphanPluginDirs(t *testing.T) {
	installDir := t.TempDir()
	m := testManagerWithInstallDir(t, installDir)

	writePluginPkg := func(dir, name string) {
		t.Helper()
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		raw := `{"name":"` + name + `","version":"0.1.0","doimus":{"type":"native"}}`
		if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(raw), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	registered := filepath.Join(installDir, "doimus-kept")
	orphan := filepath.Join(installDir, "doimus-orphan")
	notAPlugin := filepath.Join(installDir, "not-a-plugin")
	writePluginPkg(registered, "doimus-kept")
	writePluginPkg(orphan, "doimus-orphan")
	if err := os.MkdirAll(notAPlugin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(notAPlugin, "readme.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	const id = "test-kept"
	m.plugins[id] = &Plugin{
		ID:          id,
		PackageName: "doimus-kept",
		DisplayName: "Kept",
		Status:      "stopped",
		Enabled:     false,
		Config:      map[string]any{},
	}

	m.RestartRunning()

	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Fatalf("orphan plugin dir should be removed, stat err = %v", err)
	}
	if _, err := os.Stat(registered); err != nil {
		t.Fatalf("registered plugin dir must be kept: %v", err)
	}
	if _, err := os.Stat(notAPlugin); err != nil {
		t.Fatalf("non-plugin dir must be left alone: %v", err)
	}
}

func TestStartPlugin_NilPlugin(t *testing.T) {
	m := &Manager{
		log: slog.New(slog.DiscardHandler),
	}

	if err := m.startPlugin(nil); err == nil {
		t.Fatalf("startPlugin(nil) returned nil error; want non-nil")
	}
}

func TestMergePluginDeviceMetadataPreservesRoomAndName(t *testing.T) {
	existing := &registry.Device{
		ID:        "device-1",
		Name:      "Kitchen Lamp",
		Room:      "Kitchen",
		CreatedAt: time.Date(2026, 5, 11, 9, 0, 0, 0, time.UTC),
	}
	incoming := &registry.Device{
		ID:   "device-1",
		Name: "Lamp",
		Room: "",
	}

	mergePluginDeviceMetadata(existing, incoming)

	if incoming.Name != "Kitchen Lamp" {
		t.Fatalf("incoming.Name = %q; want Kitchen Lamp", incoming.Name)
	}
	if incoming.Room != "Kitchen" {
		t.Fatalf("incoming.Room = %q; want Kitchen", incoming.Room)
	}
	if !incoming.CreatedAt.Equal(existing.CreatedAt) {
		t.Fatalf("incoming.CreatedAt = %v; want %v", incoming.CreatedAt, existing.CreatedAt)
	}
}

func TestPreserveUserFieldsOnCollisionKeepsUserRoom(t *testing.T) {
	existing := &registry.Device{ID: "device-1", Name: "Kitchen Lamp", Room: "Kitchen"}
	incoming := &registry.Device{ID: "device-1", Name: "Lamp", Room: ""}

	preserveUserFieldsOnCollision(existing, incoming)

	if incoming.Room != "Kitchen" {
		t.Fatalf("incoming.Room = %q; want Kitchen preserved on ID collision", incoming.Room)
	}
	// The incoming plugin still names the device — only empty fields are filled.
	if incoming.Name != "Lamp" {
		t.Fatalf("incoming.Name = %q; want Lamp (plugin value kept)", incoming.Name)
	}
}

func TestPreserveUserFieldsOnCollisionKeepsPluginRoom(t *testing.T) {
	existing := &registry.Device{ID: "device-1", Room: "Kitchen"}
	incoming := &registry.Device{ID: "device-1", Room: "Bridge Room"}

	preserveUserFieldsOnCollision(existing, incoming)

	if incoming.Room != "Bridge Room" {
		t.Fatalf("incoming.Room = %q; want the plugin-declared room kept", incoming.Room)
	}
}

func TestPreserveUserFieldsOnCollisionNilSafe(t *testing.T) {
	preserveUserFieldsOnCollision(nil, &registry.Device{})
	preserveUserFieldsOnCollision(&registry.Device{}, nil)
}

func TestMergePluginDeviceMetadataDropsStaleUI(t *testing.T) {
	existing := &registry.Device{
		ID: "device-1",
		Metadata: map[string]any{
			"ui":   map[string]any{"sections": []any{}},
			"icon": "camera",
			"zone": "south",
		},
	}
	incoming := &registry.Device{ID: "device-1"}

	mergePluginDeviceMetadata(existing, incoming)

	if _, ok := incoming.Metadata["ui"]; ok {
		t.Fatalf("incoming.Metadata[ui] = %v; want dropped when the plugin no longer sends it", incoming.Metadata["ui"])
	}
	// Every plugin-owned key is authoritative now, including icon.
	if _, ok := incoming.Metadata["icon"]; ok {
		t.Fatalf("incoming.Metadata[icon] = %v; want dropped", incoming.Metadata["icon"])
	}
	// Genuinely user-owned keys are still carried over.
	if incoming.Metadata["zone"] != "south" {
		t.Fatalf("incoming.Metadata[zone] = %v; want south", incoming.Metadata["zone"])
	}
}

func TestMergePluginDeviceMetadataKeepsIncomingUI(t *testing.T) {
	existing := &registry.Device{
		ID:       "device-1",
		Metadata: map[string]any{"ui": map[string]any{"sections": []any{"old"}}},
	}
	incoming := &registry.Device{
		ID:       "device-1",
		Metadata: map[string]any{"ui": map[string]any{"sections": []any{"new"}}},
	}

	mergePluginDeviceMetadata(existing, incoming)

	ui, ok := incoming.Metadata["ui"].(map[string]any)
	if !ok {
		t.Fatalf("incoming.Metadata[ui] = %v; want the plugin-provided descriptor", incoming.Metadata["ui"])
	}
	sections, ok := ui["sections"].([]any)
	if !ok || len(sections) != 1 || sections[0] != "new" {
		t.Fatalf("incoming.Metadata[ui].sections = %v; want [new]", ui["sections"])
	}
}

func TestMergePluginDeviceMetadataNoUIRegistrationClearsStale(t *testing.T) {
	existing := &registry.Device{
		ID:       "device-1",
		Metadata: map[string]any{"ui": map[string]any{"sections": []any{}}},
	}
	// Plugin re-registers with no metadata at all, as the Tuya plugin now does
	// for cameras whose descriptor has no applicable rows.
	incoming := &registry.Device{ID: "device-1"}

	mergePluginDeviceMetadata(existing, incoming)

	if _, ok := incoming.Metadata["ui"]; ok {
		t.Fatalf("incoming.Metadata[ui] = %v; want a ui-less metadata map", incoming.Metadata["ui"])
	}
	if incoming.Metadata == nil {
		t.Fatalf("incoming.Metadata = nil; want an initialized empty map")
	}
}

func TestMergePluginDeviceMetadataDropsStaleNotificationCooldown(t *testing.T) {
	existing := &registry.Device{
		ID: "device-1",
		Metadata: map[string]any{
			"notification_cooldown": map[string]any{"motion": 300000.0},
			"icon":                  "camera",
			"zone":                  "south",
		},
	}
	// The plugin re-registers without a cooldown: the device is no longer
	// battery-powered, so the old window must not survive.
	incoming := &registry.Device{ID: "device-1"}

	mergePluginDeviceMetadata(existing, incoming)

	if _, ok := incoming.Metadata["notification_cooldown"]; ok {
		t.Fatalf("incoming.Metadata[notification_cooldown] = %v; want dropped when the plugin no longer sends it",
			incoming.Metadata["notification_cooldown"])
	}
	// Non-authoritative, user-owned keys are still carried over.
	if incoming.Metadata["zone"] != "south" {
		t.Fatalf("incoming.Metadata[zone] = %v; want south", incoming.Metadata["zone"])
	}
}

func TestMergePluginDeviceMetadataKeepsUserHiddenFlag(t *testing.T) {
	existing := &registry.Device{
		ID:       "device-1",
		Metadata: map[string]any{"hidden": true, "ui": map[string]any{"sections": []any{}}},
	}
	incoming := &registry.Device{ID: "device-1"}

	mergePluginDeviceMetadata(existing, incoming)

	if incoming.Metadata["hidden"] != true {
		t.Fatalf("incoming.Metadata[hidden] = %v; want true to survive plugin re-registration", incoming.Metadata["hidden"])
	}
}

func TestDevicePayloadUnmarshalPreservesExtraFields(t *testing.T) {
	raw := []byte(`{
		"id":"contatore-1",
		"name":"Contatore",
		"type":"sensor",
		"room":"Utility",
		"state":{"power":12.4},
		"capabilities":["power"],
		"metadata":{"model":"X1"},
		"consumptions":[1.2,1.5],
		"tariff":"day"
	}`)

	var dev registry.Device
	if err := json.Unmarshal(raw, &dev); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if dev.Extra["tariff"] != "day" {
		t.Fatalf("Extra[tariff] = %v; want day", dev.Extra["tariff"])
	}
	if _, ok := dev.Extra["consumptions"].([]any); !ok {
		t.Fatalf("Extra[consumptions] = %T; want []any", dev.Extra["consumptions"])
	}
	if dev.ID != "contatore-1" {
		t.Fatalf("ID = %q; want contatore-1", dev.ID)
	}
	if dev.Type != registry.TypeSensor {
		t.Fatalf("Type = %q; want sensor", dev.Type)
	}
}

// ─── TestPluginRowRepositoryField ──────────────────────────────────────────────

func TestPluginRowRepositoryField_roundTrip(t *testing.T) {
	store := newTestStore(t)

	row := registry.PluginRow{
		ID:          "test-id",
		PackageName: "doimus-test",
		Repository:  "https://github.com/doimushome/doimus-test",
		DisplayName: "Test Plugin",
		Version:     "1.0.0",
		Source:      "git",
		Status:      "stopped",
		Config:      "{}",
		CreatedAt:   time.Now(),
	}

	if err := store.SavePluginRow(row); err != nil {
		t.Fatalf("SavePluginRow: %v", err)
	}

	loaded, err := store.GetPluginRow("test-id")
	if err != nil {
		t.Fatalf("GetPluginRow: %v", err)
	}
	if loaded == nil {
		t.Fatal("GetPluginRow returned nil")
	}
	if loaded.Repository != "https://github.com/doimushome/doimus-test" {
		t.Errorf("Repository = %q; want %q", loaded.Repository, "https://github.com/doimushome/doimus-test")
	}
	if loaded.PackageName != "doimus-test" {
		t.Errorf("PackageName = %q; want %q", loaded.PackageName, "doimus-test")
	}
	if loaded.Source != "git" {
		t.Errorf("Source = %q; want %q", loaded.Source, "git")
	}
}

func TestPluginRowRepositoryField_emptyDefault(t *testing.T) {
	store := newTestStore(t)

	row := registry.PluginRow{
		ID:          "test-id-2",
		PackageName: "legacy-plugin",
		DisplayName: "Legacy Plugin",
		Version:     "1.0.0",
		Status:      "running",
		Config:      "{}",
		CreatedAt:   time.Now(),
	}

	if err := store.SavePluginRow(row); err != nil {
		t.Fatalf("SavePluginRow: %v", err)
	}

	loaded, err := store.GetPluginRow("test-id-2")
	if err != nil {
		t.Fatalf("GetPluginRow: %v", err)
	}
	if loaded.Repository != "" {
		t.Errorf("Repository for legacy plugin = %q; want empty string", loaded.Repository)
	}
}

// ─── TestInstall_GitClone ──────────────────────────────────────────────────────

// TestInstall_GitClone verifies that Install() runs `git clone` with the correct
// arguments by cloning a real local git repository.
func TestInstall_GitClone(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available on this system")
	}
	// Local file:// clones are gated behind a dev-only env flag.
	t.Setenv("DOIMUS_ALLOW_LOCAL_GIT", "1")

	// Create a minimal local git repo to clone from.
	remoteDir := t.TempDir()
	initCmd := exec.Command("git", "init", remoteDir)
	out, err := initCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}

	// Configure git user for the test repo.
	for _, cfg := range []string{"user.name", "user.email"} {
		args := []string{"-C", remoteDir, "config", cfg, "test@test.com"}
		if cfg == "user.name" {
			args[4] = "Test User"
		}
		cmd := exec.Command("git", args...)
		if o, e := cmd.CombinedOutput(); e != nil {
			t.Fatalf("git config %s: %v\n%s", cfg, e, o)
		}
	}

	// Create a minimal plugin and commit it.
	pkg := `{"name":"doimus-test","version":"1.0.0","main":"index.js"}`
	if err := os.WriteFile(filepath.Join(remoteDir, "package.json"), []byte(pkg), 0644); err != nil {
		t.Fatal(err)
	}
	// Provide a minimal plugin so the runner can load it.
	indexJS := `module.exports = { start() {}, stop() {} };
`
	if err := os.WriteFile(filepath.Join(remoteDir, "index.js"), []byte(indexJS), 0644); err != nil {
		t.Fatal(err)
	}
	exec.Command("git", "-C", remoteDir, "add", ".").Run()
	exec.Command("git", "-C", remoteDir, "commit", "-m", "initial").Run()

	installDir := t.TempDir()
	store := newTestStore(t)
	reg, err := registry.NewRegistry(store)
	if err != nil {
		t.Fatalf("new registry: %v", err)
	}

	m := &Manager{
		plugins:    make(map[string]*Plugin),
		sandboxes:  make(map[string]*Sandbox),
		store:      store,
		reg:        reg,
		hub:        mockHub{},
		nodePath:   "node",
		installDir: installDir,
		log:        slog.New(slog.DiscardHandler),
	}

	// Clean up sandbox goroutines after the test.
	t.Cleanup(func() {
		m.mu.Lock()
		for id, sb := range m.sandboxes {
			sb.Stop()
			delete(m.sandboxes, id)
		}
		m.mu.Unlock()
	})

	// Use file:// URL to clone from local repo.
	repoURL := "file://" + remoteDir
	p, err := m.Install("doimus-test", repoURL, nil)
	if err != nil {
		t.Fatalf("Install: %v", err)
	}

	if p.PackageName != "doimus-test" {
		t.Errorf("PackageName = %q; want %q", p.PackageName, "doimus-test")
	}
	if p.Repository != repoURL {
		t.Errorf("Repository = %q; want %q", p.Repository, repoURL)
	}
	if p.Status == "error" && !strings.Contains(p.ErrorMessage, "operation not permitted") {
		t.Errorf("Status = error; install should have succeeded: %s", p.ErrorMessage)
	}
	if p.Version != "1.0.0" {
		t.Errorf("Version = %q; want %q", p.Version, "1.0.0")
	}

	// Verify the directory was created and contains the cloned files.
	clonedDir := filepath.Join(installDir, "doimus-test")
	if _, err := os.Stat(filepath.Join(clonedDir, "package.json")); err != nil {
		t.Errorf("cloned package.json not found: %v", err)
	}

	// Verify it was persisted.
	rows, err := store.GetAllPluginRows()
	if err != nil {
		t.Fatalf("GetAllPluginRows: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("expected 1 plugin row, got %d", len(rows))
	}
	if rows[0].Repository != repoURL {
		t.Errorf("persisted Repository = %q; want %q", rows[0].Repository, repoURL)
	}
}

// ─── TestUpdate_GitPull ────────────────────────────────────────────────────────

// TestUpdate_GitPull verifies that Update() runs `git pull` and picks up new
// commits from the remote repository.
func TestUpdate_GitPull(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available on this system")
	}

	// Create a remote repo with an initial commit.
	remoteDir := t.TempDir()
	exec.Command("git", "init", remoteDir).Run()
	for _, cfg := range []string{"user.name", "user.email"} {
		args := []string{"-C", remoteDir, "config", cfg, "test@test.com"}
		if cfg == "user.name" {
			args[4] = "Test User"
		}
		exec.Command("git", args...).Run()
	}
	pkg1 := `{"name":"doimus-update-test","version":"1.0.0","main":"index.js"}`
	os.WriteFile(filepath.Join(remoteDir, "package.json"), []byte(pkg1), 0644)
	exec.Command("git", "-C", remoteDir, "add", ".").Run()
	exec.Command("git", "-C", remoteDir, "commit", "-m", "v1.0.0").Run()

	// Create a second commit with a bumped version and updated index.js.
	pkg2 := `{"name":"doimus-update-test","version":"1.1.0","main":"index.js"}`
	os.WriteFile(filepath.Join(remoteDir, "package.json"), []byte(pkg2), 0644)
	// index.js is unchanged between versions.
	indexJS2 := `module.exports = { start() {}, stop() {} };
`
	os.WriteFile(filepath.Join(remoteDir, "index.js"), []byte(indexJS2), 0644)
	exec.Command("git", "-C", remoteDir, "add", ".").Run()
	exec.Command("git", "-C", remoteDir, "commit", "-m", "v1.1.0").Run()

	installDir := t.TempDir()

	// First, manually clone at the initial commit (before the version bump).
	pluginDir := filepath.Join(installDir, "doimus-update-test")
	cloneCmd := exec.Command("git", "clone", "file://"+remoteDir, pluginDir)
	if out, err := cloneCmd.CombinedOutput(); err != nil {
		t.Fatalf("setup clone: %v\n%s", err, out)
	}

	// Reset the local clone to the first commit so an update is needed.
	// Use TrimSpace because Output() appends a trailing newline.
	firstCommit := exec.Command("git", "-C", pluginDir, "rev-list", "--max-parents=0", "HEAD")
	firstHash, _ := firstCommit.Output()
	exec.Command("git", "-C", pluginDir, "reset", "--hard", strings.TrimSpace(string(firstHash))).Run()

	// Update the version in the local clone to match the reset state.
	os.WriteFile(filepath.Join(pluginDir, "package.json"), []byte(pkg1), 0644)

	store := newTestStore(t)
	pluginID := "update-test-id"
	// Pre-populate the store so startPlugin's integrity check finds the row.
	if err := store.SavePluginRow(registry.PluginRow{
		ID:          pluginID,
		PackageName: "doimus-update-test",
		Version:     "1.0.0",
		Status:      "stopped",
		Config:      "{}",
		CreatedAt:   time.Now(),
	}); err != nil {
		t.Fatalf("SavePluginRow: %v", err)
	}
	reg, err := registry.NewRegistry(store)
	if err != nil {
		t.Fatalf("new registry: %v", err)
	}

	m := &Manager{
		plugins:    make(map[string]*Plugin),
		sandboxes:  make(map[string]*Sandbox),
		store:      store,
		reg:        reg,
		hub:        mockHub{},
		nodePath:   "node",
		installDir: installDir,
		log:        slog.New(slog.DiscardHandler),
	}

	m.plugins[pluginID] = &Plugin{
		ID:          pluginID,
		PackageName: "doimus-update-test",
		Repository:  "file://" + remoteDir,
		DisplayName: "doimus-update-test",
		Version:     "1.0.0",
		Status:      "running",
	}

	// Clean up sandbox goroutines after the test.
	t.Cleanup(func() {
		m.mu.Lock()
		if sb, ok := m.sandboxes[pluginID]; ok {
			sb.Stop()
			delete(m.sandboxes, pluginID)
		}
		m.mu.Unlock()
	})

	updated, err := m.Update(pluginID)
	if err != nil {
		t.Fatalf("Update: %v", err)
	}

	if updated.Version != "1.1.0" {
		t.Errorf("Version after update = %q; want %q", updated.Version, "1.1.0")
	}
}

// ─── TestManifestActions ──────────────────────────────────────────────────────

// A plugin's declared actions travel with it to the client, so the app can offer
// the control (e.g. a device-scoped "Refresh") without hardcoding it.
func TestGetAllIncludesManifestActions(t *testing.T) {
	installDir := t.TempDir()
	pkgDir := filepath.Join(installDir, "doimus-demo")
	if err := os.MkdirAll(pkgDir, 0755); err != nil {
		t.Fatal(err)
	}
	manifest := `{"name":"doimus-demo","version":"1.0.0","doimus":{"actions":[{"name":"demo.refresh","label":"Refresh","scope":"device"}]}}`
	if err := os.WriteFile(filepath.Join(pkgDir, "package.json"), []byte(manifest), 0644); err != nil {
		t.Fatal(err)
	}

	m := testManagerWithInstallDir(t, installDir)
	m.plugins["p1"] = &Plugin{ID: "p1", PackageName: "doimus-demo", Enabled: true, Config: map[string]any{}}

	got := m.GetAll()
	if len(got) != 1 {
		t.Fatalf("GetAll returned %d plugins; want 1", len(got))
	}
	if len(got[0].Actions) != 1 || got[0].Actions[0].Name != "demo.refresh" ||
		got[0].Actions[0].Scope != "device" || got[0].Actions[0].Label != "Refresh" {
		t.Fatalf("actions = %+v; want the declared demo.refresh (device, Refresh)", got[0].Actions)
	}
}

// ─── TestRegisterLocalPlugins ─────────────────────────────────────────────────

func testManagerWithInstallDir(t *testing.T, installDir string) *Manager {
	t.Helper()
	store := newTestStore(t)
	reg, err := registry.NewRegistry(store)
	if err != nil {
		t.Fatalf("new registry: %v", err)
	}
	return &Manager{
		plugins:    make(map[string]*Plugin),
		sandboxes:  make(map[string]*Sandbox),
		store:      store,
		reg:        reg,
		hub:        mockHub{},
		nodePath:   "node",
		installDir: installDir,
		log:        slog.New(slog.DiscardHandler),
	}
}

// TestSyncLocalPlugin verifies that a local plugin's container directory is
// rebuilt from the host's repo: a stale whole-repo link — the layout in
// which the plugin resolved its dependencies against the host — is replaced
// by a directory the container owns, and the dependencies are installed.
func TestSyncLocalPlugin(t *testing.T) {
	root := t.TempDir()
	installDir := t.TempDir()

	pluginDir := filepath.Join(root, "doimus-local-test")
	os.MkdirAll(filepath.Join(pluginDir, "src"), 0755)
	os.WriteFile(filepath.Join(pluginDir, "package.json"), []byte(`{
		"name": "doimus-local-test",
		"version": "0.1.0",
		"main": "src/index.js",
		"doimus": {"type": "native"}
	}`), 0644)
	os.WriteFile(filepath.Join(pluginDir, "src", "index.js"), []byte("module.exports={};"), 0644)

	m := testManagerWithInstallDir(t, installDir)
	m.localPluginsRoot = root
	var installed []string
	m.installDeps = func(dir string, pinned bool) ([]byte, error) {
		installed = append(installed, dir)
		// npm creates the tree it installs into, and the staleness check
		// looks for it.
		if err := os.MkdirAll(filepath.Join(dir, "node_modules"), 0755); err != nil {
			return nil, err
		}
		return nil, nil
	}

	// The layout before this change: the whole repo symlinked into the
	// install dir, so the plugin resolved its dependencies against the host.
	link := filepath.Join(installDir, "doimus-local-test")
	if err := os.Symlink(pluginDir, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	m.syncLocalPlugin("doimus-local-test")

	info, err := os.Lstat(link)
	if err != nil {
		t.Fatalf("plugin dir: %v", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("the stale whole-repo link must be replaced by a real directory")
	}
	if len(installed) != 1 || installed[0] != link {
		t.Fatalf("dependencies installed = %v; want [%s]", installed, link)
	}

	// The source is linked to the host, so an edit is live.
	srcInfo, err := os.Lstat(filepath.Join(link, "src"))
	if err != nil {
		t.Fatalf("source not linked: %v", err)
	}
	if srcInfo.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("expected the source to be symlinked, got mode %v", srcInfo.Mode())
	}

	// A second sync with nothing changed installs nothing.
	installed = nil
	m.syncLocalPlugin("doimus-local-test")
	if len(installed) != 0 {
		t.Fatalf("dependencies reinstalled without a change: %v", installed)
	}

	// A changed manifest reinstalls.
	os.WriteFile(filepath.Join(pluginDir, "package.json"), []byte(`{
		"name": "doimus-local-test",
		"version": "0.2.0",
		"main": "src/index.js",
		"doimus": {"type": "native"}
	}`), 0644)
	m.syncLocalPlugin("doimus-local-test")
	if len(installed) != 1 {
		t.Fatalf("dependencies installed = %v; want one install after the manifest changed", installed)
	}
}

// TestLocalDevPlugin verifies that a plugin running from a local repo is
// recognised from its directory, whatever the row says: a plugin installed
// from git can have its directory shadowed by a local repo, and then the row
// and the directory disagree.
func TestLocalDevPlugin(t *testing.T) {
	root := t.TempDir()
	installDir := t.TempDir()

	repoDir := filepath.Join(root, "doimus-local-test")
	os.MkdirAll(filepath.Join(repoDir, "src"), 0755)
	os.WriteFile(filepath.Join(repoDir, "package.json"), []byte(`{"name":"doimus-local-test","doimus":{"type":"native"}}`), 0644)

	m := testManagerWithInstallDir(t, installDir)
	m.localPluginsRoot = root
	p := &Plugin{PackageName: "doimus-local-test", Source: "git"}

	// The whole repo linked into place.
	link := filepath.Join(installDir, "doimus-local-test")
	if err := os.Symlink(repoDir, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if !m.localDevPlugin(p) {
		t.Error("a repo linked into place must be recognised as a local dev plugin")
	}

	// The container's own directory, with the source linked into it.
	if err := os.Remove(link); err != nil {
		t.Fatalf("remove: %v", err)
	}
	os.MkdirAll(filepath.Join(link, "node_modules"), 0755)
	if err := os.Symlink(filepath.Join(repoDir, "src"), filepath.Join(link, "src")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if !m.localDevPlugin(p) {
		t.Error("a container directory holding a local repo must be recognised")
	}

	// A plugin installed from git, with nothing of the host's in it.
	other := filepath.Join(installDir, "doimus-git")
	os.MkdirAll(filepath.Join(other, "node_modules"), 0755)
	os.WriteFile(filepath.Join(other, "package.json"), []byte(`{}`), 0644)
	if m.localDevPlugin(&Plugin{PackageName: "doimus-git", Source: "git"}) {
		t.Error("a git install must not be taken for a local dev plugin")
	}
}

// TestRegisterLocalPlugins verifies that locally developed plugin repos are
// wired into the install dir as a directory the container owns, registered,
// and returned.
func TestRegisterLocalPlugins(t *testing.T) {
	root := t.TempDir()
	installDir := t.TempDir()

	// A valid doimus plugin repo.
	pluginDir := filepath.Join(root, "doimus-local-test")
	os.MkdirAll(pluginDir, 0755)
	os.WriteFile(filepath.Join(pluginDir, "package.json"), []byte(`{
		"name": "doimus-local-test",
		"version": "0.1.0",
		"main": "index.js",
		"doimus": {"type": "native"}
	}`), 0644)
	os.MkdirAll(filepath.Join(pluginDir, "src"), 0755)
	os.WriteFile(filepath.Join(pluginDir, "src", "index.js"), []byte("module.exports={};"), 0644)
	// The host's dependency tree must not be reachable from the plugin dir:
	// an npm install or a repo recreate on the host would then take the
	// running plugin down with it.
	os.MkdirAll(filepath.Join(pluginDir, "node_modules", "some-dep"), 0755)
	os.WriteFile(filepath.Join(pluginDir, "node_modules", "some-dep", "index.js"), []byte("module.exports=1;"), 0644)

	// A non-plugin directory (missing doimus block) must be ignored.
	os.MkdirAll(filepath.Join(root, "not-a-plugin"), 0755)
	os.WriteFile(filepath.Join(root, "not-a-plugin", "package.json"), []byte(`{"name":"not-a-plugin"}`), 0644)

	// A plain file must be ignored.
	os.WriteFile(filepath.Join(root, "somefile.txt"), []byte("hi"), 0644)

	m := testManagerWithInstallDir(t, installDir)
	n, err := m.RegisterLocalPlugins(root)
	if err != nil {
		t.Fatalf("RegisterLocalPlugins: %v", err)
	}
	if n != 1 {
		t.Fatalf("registered = %d; want 1", n)
	}

	link := filepath.Join(installDir, "doimus-local-test")
	info, err := os.Lstat(link)
	if err != nil {
		t.Fatalf("plugin dir not created: %v", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("plugin dir must be a real directory, got mode %v", info.Mode())
	}

	// The source is symlinked to the host, so an edit is live.
	srcInfo, err := os.Lstat(filepath.Join(link, "src"))
	if err != nil {
		t.Fatalf("source not linked: %v", err)
	}
	if srcInfo.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("expected the source to be symlinked, got mode %v", srcInfo.Mode())
	}
	target, err := os.Readlink(filepath.Join(link, "src"))
	if err != nil {
		t.Fatalf("readlink: %v", err)
	}
	if target != filepath.Join(pluginDir, "src") {
		t.Errorf("source link = %q; want %q", target, filepath.Join(pluginDir, "src"))
	}

	// The manifest is copied, not linked: npm writes the lockfile next to it.
	manifest, err := os.ReadFile(filepath.Join(link, "package.json"))
	if err != nil {
		t.Fatalf("manifest not copied: %v", err)
	}
	if !bytes.Contains(manifest, []byte(`"doimus-local-test"`)) {
		t.Errorf("copied manifest = %s", manifest)
	}

	// The host's dependency tree stays on the host.
	if _, err := os.Stat(filepath.Join(link, "node_modules", "some-dep")); !os.IsNotExist(err) {
		t.Errorf("the host's node_modules must not be reachable from the plugin dir (err=%v)", err)
	}

	// Ensure it was registered in memory and persisted.
	m.mu.RLock()
	found := false
	var registered *Plugin
	for _, p := range m.plugins {
		if p.PackageName == "doimus-local-test" {
			found = true
			registered = p
		}
	}
	m.mu.RUnlock()
	if !found {
		t.Fatal("local plugin not registered in manager")
	}
	if registered.Repository != "local" || registered.Source != "local" {
		t.Errorf("unexpected repository/source: %q / %q", registered.Repository, registered.Source)
	}
	if len(getPluginRows(t, m.store)) != 1 {
		t.Errorf("saved rows = %d; want 1", len(getPluginRows(t, m.store)))
	}
}

// TestRegisterLocalPlugins_NoDuplicates verifies that an already-registered
// package is skipped on a second scan.
func TestRegisterLocalPlugins_NoDuplicates(t *testing.T) {
	root := t.TempDir()
	installDir := t.TempDir()

	pluginDir := filepath.Join(root, "doimus-local-test")
	os.MkdirAll(pluginDir, 0755)
	os.WriteFile(filepath.Join(pluginDir, "package.json"), []byte(`{
		"name": "doimus-local-test",
		"version": "0.1.0",
		"main": "index.js",
		"doimus": {"type": "native"}
	}`), 0644)

	m := testManagerWithInstallDir(t, installDir)
	if _, err := m.RegisterLocalPlugins(root); err != nil {
		t.Fatalf("first RegisterLocalPlugins: %v", err)
	}
	n, err := m.RegisterLocalPlugins(root)
	if err != nil {
		t.Fatalf("second RegisterLocalPlugins: %v", err)
	}
	if n != 0 {
		t.Errorf("second scan registered %d; want 0", n)
	}
	if len(getPluginRows(t, m.store)) != 1 {
		t.Errorf("saved rows = %d; want 1", len(getPluginRows(t, m.store)))
	}
}

// TestRegisterLocalPlugins_ScopedName verifies that a repo whose package.json
// declares a scoped name (e.g. "@doimus/ring") is registered under its directory
// name, which is what the sandbox resolves.
func TestRegisterLocalPlugins_ScopedName(t *testing.T) {
	root := t.TempDir()
	installDir := t.TempDir()

	pluginDir := filepath.Join(root, "doimus-ring")
	os.MkdirAll(pluginDir, 0755)
	os.WriteFile(filepath.Join(pluginDir, "package.json"), []byte(`{
		"name": "@doimus/ring",
		"version": "0.1.0",
		"main": "index.js",
		"doimus": {"type": "native"}
	}`), 0644)

	m := testManagerWithInstallDir(t, installDir)
	n, err := m.RegisterLocalPlugins(root)
	if err != nil {
		t.Fatalf("RegisterLocalPlugins: %v", err)
	}
	if n != 1 {
		t.Fatalf("registered = %d; want 1", n)
	}

	m.mu.RLock()
	found := false
	for _, p := range m.plugins {
		if p.PackageName == "doimus-ring" {
			found = true
		}
	}
	m.mu.RUnlock()
	if !found {
		t.Fatal("scoped plugin not registered under directory name")
	}

	link := filepath.Join(installDir, "doimus-ring")
	if info, err := os.Lstat(link); err != nil || info.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("expected a real directory at %s (err=%v)", link, err)
	}
}

// TestRegisterLocalPlugins_IgnoresPackageName verifies that the name declared in
// package.json is never used as a path component — a malicious name cannot cause
// traversal, and registration uses the (safe) directory name instead.
func TestRegisterLocalPlugins_IgnoresPackageName(t *testing.T) {
	root := t.TempDir()
	installDir := t.TempDir()

	for _, dirName := range []string{"doimus-ok", "doimus-bad"} {
		d := filepath.Join(root, dirName)
		os.MkdirAll(d, 0755)
		name := "doimus-ok"
		if dirName == "doimus-bad" {
			name = "../../escape"
		}
		os.WriteFile(filepath.Join(d, "package.json"), []byte(`{
			"name": "`+name+`",
			"version": "0.1.0",
			"main": "index.js",
			"doimus": {"type": "native"}
		}`), 0644)
	}

	m := testManagerWithInstallDir(t, installDir)
	n, err := m.RegisterLocalPlugins(root)
	if err != nil {
		t.Fatalf("RegisterLocalPlugins: %v", err)
	}
	// Both register under their directory names; the malicious package.json
	// name is never used.
	if n != 2 {
		t.Fatalf("registered = %d; want 2", n)
	}

	m.mu.RLock()
	for _, p := range m.plugins {
		if p.PackageName == "../../escape" {
			m.mu.RUnlock()
			t.Fatal("malicious package.json name was used as package name")
		}
	}
	m.mu.RUnlock()

	// No stray symlink should exist outside installDir.
	if _, err := os.Stat(filepath.Join(installDir, "..", "..", "escape")); err == nil {
		t.Fatal("path traversal symlink created")
	}
}

// ─── TestHandleDeviceUpdateNoOpSuppression ────────────────────────────────────

// newTestManagerForDeviceUpdates builds a Manager wired up to a real SQLite
// registry, intended for exercising handleDeviceUpdate in isolation.
func newTestManagerForDeviceUpdates(t *testing.T, hub automation.EventBroadcaster) (*Manager, *registry.Registry) {
	t.Helper()
	store := newTestStore(t)
	reg, err := registry.NewRegistry(store)
	if err != nil {
		t.Fatalf("new registry: %v", err)
	}
	m := &Manager{
		plugins:          make(map[string]*Plugin),
		sandboxes:        make(map[string]*Sandbox),
		pendingUpdates:   make(map[string][]map[string]any),
		store:            store,
		reg:              reg,
		hub:              hub,
		nodePath:         "node",
		installDir:       "/tmp",
		log:              slog.New(slog.DiscardHandler),
		lastInboundState: make(map[string]string),
	}
	return m, reg
}

func TestHandleDeviceUpdateBroadcastsFirstUpdate(t *testing.T) {
	hub := &countingHub{}
	m, reg := newTestManagerForDeviceUpdates(t, hub)
	deviceID := "cam-1"
	if err := reg.Save(&registry.Device{
		ID:       deviceID,
		Name:     "Cam",
		Type:     registry.TypeCamera,
		PluginID: "p",
		State:    map[string]any{"motion": false},
	}); err != nil {
		t.Fatalf("save device: %v", err)
	}

	p := &Plugin{ID: "p", PackageName: "p", DisplayName: "P", Status: "running"}
	m.handleDeviceUpdate(p, deviceID, map[string]any{"motion": false})

	if got := hub.deviceUpdateCount(); got != 1 {
		t.Fatalf("first update should broadcast; broadcasts=%d", got)
	}
}

// TestRememberDeviceStateRebaselinesNoOpCache pins the fix for a plugin restart
// that re-registers a device with a changed value.
//
// Registration writes the state through the registry, which never touched the
// no-op dedup cache. So the cache kept the PRE-restart entry while the stored
// value came from the new registration, and the first update restoring the
// earlier value was dropped as a duplicate — leaving the device stuck on the
// registration value. Re-baselining the cache on registration fixes it.
func TestRememberDeviceStateRebaselinesNoOpCache(t *testing.T) {
	hub := &countingHub{}
	m, reg := newTestManagerForDeviceUpdates(t, hub)
	deviceID := "cam-1"
	p := &Plugin{ID: "p", PackageName: "p", DisplayName: "P", Status: "running"}

	// The stale entry a pre-restart process left behind.
	m.lastInboundState[deviceID] = canonicalizeState(map[string]any{"online": true})

	if err := reg.Save(&registry.Device{
		ID:       deviceID,
		Name:     "Cam",
		Type:     registry.TypeCamera,
		PluginID: "p",
		State:    map[string]any{"online": false},
	}); err != nil {
		t.Fatalf("save device: %v", err)
	}

	// Without the re-baseline the correction is silently dropped.
	m.handleDeviceUpdate(p, deviceID, map[string]any{"online": true})
	if got := hub.deviceUpdateCount(); got != 0 {
		t.Fatalf("precondition: the stale cache must drop the update; broadcasts=%d", got)
	}

	// After a registration re-baselines the cache, the same correction lands.
	m.rememberDeviceState(deviceID, map[string]any{"online": false})
	m.handleDeviceUpdate(p, deviceID, map[string]any{"online": true})
	if got := hub.deviceUpdateCount(); got != 1 {
		t.Fatalf("re-baselined cache must let the correction through; broadcasts=%d", got)
	}

	// And the dedup still works for a genuine repeated send.
	m.handleDeviceUpdate(p, deviceID, map[string]any{"online": true})
	if got := hub.deviceUpdateCount(); got != 1 {
		t.Errorf("a repeated identical send must stay suppressed; broadcasts=%d", got)
	}
}

// TestCleanupDevicesKeepsDevicesSeenThisSession pins the fix for the stale
// sweep racing slow registrants.
//
// A Tapo camera is only discovered on the LAN ~16s after the plugin starts.
// The sweep used to run 15s after boot and judged staleness by wall-clock age
// alone, so it deleted the camera a second before the plugin registered it —
// and the device was then re-created from scratch, losing its room assignment
// and its creation date.
//
// A device is stale only when its owning plugin never mentioned it in this
// session.
func TestCleanupDevicesKeepsDevicesSeenThisSession(t *testing.T) {
	hub := &countingHub{}
	m, reg := newTestManagerForDeviceUpdates(t, hub)

	// The plugin is installed and running, so its devices are not orphans.
	m.plugins["p"] = &Plugin{ID: "p", Enabled: true}
	m.sandboxes["p"] = &Sandbox{}

	seen := "cam-seen"
	dropped := "cam-dropped"
	for _, id := range []string{seen, dropped} {
		if err := reg.Save(&registry.Device{
			ID:       id,
			Name:     "Cam",
			Type:     registry.TypeCamera,
			PluginID: "p",
			State:    map[string]any{"motion": false},
		}); err != nil {
			t.Fatalf("save device %s: %v", id, err)
		}
	}

	// The plugin mentioned one of them this session.
	m.noteSessionDevice("p", seen)

	// A threshold in the future makes every device look old by age, so the
	// session set is the only thing that can save the one that was seen.
	m.cleanupDevices(time.Now().Add(time.Hour))

	if _, err := reg.GetByID(seen); err != nil {
		t.Fatalf("a device the plugin mentioned this session must survive the sweep: %v", err)
	}
	if _, err := reg.GetByID(dropped); err == nil {
		t.Fatal("a device the plugin never mentioned must be removed by the sweep")
	}
}

// TestStaleSweepRestoresRoomOnLateRegistration pins the fix for a slow plugin
// whose device is stale-swept seconds before it re-registers. The room is the
// user's assignment, so the re-registered row must carry it again.
//
// The in-memory window is only the fast path: past it, the persisted room
// memory still has the assignment, so a long outage keeps the room too. A
// different plugin registering the same id gets nothing.
func TestStaleSweepRestoresRoomOnLateRegistration(t *testing.T) {
	hub := &countingHub{}
	m, reg := newTestManagerForDeviceUpdates(t, hub)
	m.plugins["p"] = &Plugin{ID: "p", Enabled: true}
	m.sandboxes["p"] = &Sandbox{}
	// The plugin is alive this session (it mentioned a device), so its other
	// devices are eligible for the stale sweep.
	m.noteSessionDevice("p", "trv-alive")

	cases := []struct {
		id, room, registeringPlugin, wantRoom string
	}{
		{id: "trv-late", room: "Kitchen", registeringPlugin: "p", wantRoom: "Kitchen"},
		{id: "trv-other-plugin", room: "Bedroom", registeringPlugin: "q"},
		{id: "trv-past-window", room: "Children", registeringPlugin: "p", wantRoom: "Children"},
	}
	for _, tc := range cases {
		if err := reg.Save(&registry.Device{
			ID: tc.id, Name: "TRV", Type: registry.TypeThermostat,
			Room: tc.room, PluginID: "p", State: map[string]any{"temperature": 20.0},
		}); err != nil {
			t.Fatalf("save %s: %v", tc.id, err)
		}
	}

	m.cleanupDevices(time.Now().Add(time.Hour))
	for _, tc := range cases {
		if _, err := reg.GetByID(tc.id); err == nil {
			t.Fatalf("%s should have been stale-swept", tc.id)
		}
	}

	// One remembered room is deliberately outside the in-memory reuse window.
	m.removedRoomsMu.Lock()
	expired := m.removedRooms["trv-past-window"]
	expired.RemovedAt = time.Now().Add(-staleRoomMemory - time.Minute)
	m.removedRooms["trv-past-window"] = expired
	m.removedRoomsMu.Unlock()

	for _, tc := range cases {
		incoming := &registry.Device{ID: tc.id, Name: "TRV", Type: registry.TypeThermostat, State: map[string]any{}}
		m.restoreRemovedRoom(incoming, tc.registeringPlugin)
		if incoming.Room != tc.wantRoom {
			t.Errorf("%s: room = %q, want %q", tc.id, incoming.Room, tc.wantRoom)
		}
		if err := reg.Save(incoming); err != nil {
			t.Fatalf("re-register %s: %v", tc.id, err)
		}
		got, err := reg.GetByID(tc.id)
		if err != nil {
			t.Fatalf("read %s after re-registration: %v", tc.id, err)
		}
		if got.Room != tc.wantRoom {
			t.Errorf("%s: persisted room = %q, want %q", tc.id, got.Room, tc.wantRoom)
		}
	}
}

// TestDisabledPluginWarningClearedOnBoot pins the fix for a warning that
// outlived the run that produced it.
//
// The sandbox clears its isolation warning by reporting an empty code, but a
// disabled plugin never starts, so it never gets that chance — the row kept a
// "sandbox_isolation_unavailable" verdict describing a run that is not
// happening.
func TestDisabledPluginWarningClearedOnBoot(t *testing.T) {
	hub := &countingHub{}
	m, _ := newTestManagerForDeviceUpdates(t, hub)

	id := "disabled-plugin"
	m.plugins[id] = &Plugin{ID: id, PackageName: "p", DisplayName: "P", Enabled: false, WarningCode: "sandbox_isolation_unavailable", WarningMsg: "stale"}
	m.store.SetPluginWarning(id, "sandbox_isolation_unavailable", "stale")

	m.RestartRunning()

	if p := m.plugins[id]; p.WarningCode != "" || p.WarningMsg != "" {
		t.Fatalf("a disabled plugin must not keep a warning from a previous run; got code=%q msg=%q", p.WarningCode, p.WarningMsg)
	}
}

// A plugin update keeps the plugin's existing devices in place — the updated
// version re-registers the same ids and the registration callback merges the
// row — so the device's room, state, timeline, samples and energy history
// survive. Only devices the updated plugin never re-registers are swept once
// the registration window passes.
func TestPluginUpdatePreservesDevicesAndSweepsDroppedOnes(t *testing.T) {
	hub := &countingHub{}
	m, reg := newTestManagerForDeviceUpdates(t, hub)
	m.plugins["p"] = &Plugin{ID: "p", Enabled: true}
	m.sandboxes["p"] = &Sandbox{}

	for id, room := range map[string]string{"trv-1": "Kitchen", "trv-2": "Bathroom"} {
		if err := reg.Save(&registry.Device{
			ID: id, Name: "TRV", Type: registry.TypeThermostat,
			Room: room, PluginID: "p", State: map[string]any{"temperature": 20.0},
			CreatedAt: time.Now().Add(-time.Minute),
		}); err != nil {
			t.Fatalf("save %s: %v", id, err)
		}
	}
	if _, err := reg.UpdateState("trv-1", map[string]any{"temperature": 25.0}); err != nil {
		t.Fatalf("update state: %v", err)
	}

	updateStartedAt := time.Now()
	m.forgetPluginSessionDevices("p")

	// The updated plugin re-registers only trv-1.
	m.noteSessionDevice("p", "trv-1")
	m.sweepPluginStaleDevices("p", updateStartedAt)

	got, err := reg.GetByID("trv-1")
	if err != nil {
		t.Fatalf("trv-1 should survive the update: %v", err)
	}
	if got.Room != "Kitchen" {
		t.Errorf("trv-1 room = %q, want Kitchen", got.Room)
	}
	entries, err := reg.GetTimeline("trv-1")
	if err != nil || len(entries) == 0 {
		t.Fatalf("trv-1 timeline after update = %v (err %v), want preserved entries", entries, err)
	}
	if _, err := reg.GetByID("trv-2"); err == nil {
		t.Fatalf("trv-2 was not re-registered by the updated plugin and should be swept")
	}
}

// A device id reused by a different plugin must not inherit the old plugin's
// room from the persistent memory.
func TestRoomMemoryNotRestoredForAnotherPlugin(t *testing.T) {
	hub := &countingHub{}
	m, reg := newTestManagerForDeviceUpdates(t, hub)
	// The device's original owner is still installed, so its room belongs to it.
	m.plugins["p"] = &Plugin{ID: "p", Enabled: true}
	if err := reg.Save(&registry.Device{
		ID: "shared-id", Name: "TRV", Type: registry.TypeThermostat,
		Room: "Kitchen", PluginID: "p", State: map[string]any{"temperature": 20.0},
	}); err != nil {
		t.Fatalf("save: %v", err)
	}
	if err := reg.Delete("shared-id"); err != nil {
		t.Fatalf("delete: %v", err)
	}

	incoming := &registry.Device{ID: "shared-id", Name: "Lamp", Type: registry.TypeLight, PluginID: "q"}
	m.restoreRemovedRoom(incoming, "q")
	if incoming.Room != "" {
		t.Fatalf("a different plugin must not inherit the room; got %q", incoming.Room)
	}
}

func TestHandleDeviceUpdateBuffersUnknownDevice(t *testing.T) {
	hub := &countingHub{}
	m, _ := newTestManagerForDeviceUpdates(t, hub)
	deviceID := "never-registers"
	p := &Plugin{ID: "p", PackageName: "p", DisplayName: "P", Status: "running"}

	m.handleDeviceUpdate(p, deviceID, map[string]any{"on": true})

	if got := len(m.pendingUpdates[deviceID]); got != 1 {
		t.Fatalf("update for an unregistered device should be buffered; got %d", got)
	}
	if got := hub.deviceUpdateCount(); got != 0 {
		t.Errorf("buffered update must not broadcast; got %d", got)
	}
}

// TestPendingUpdatesAreCapped pins the bound on the pre-registration buffer.
//
// This map is only drained when the device eventually registers, and nothing
// removed entries for ids that never do — so a plugin reporting a changing
// state for an unknown device grew the Go heap one full snapshot per message
// for the life of the process.
func TestPendingUpdatesAreCapped(t *testing.T) {
	hub := &countingHub{}
	m, _ := newTestManagerForDeviceUpdates(t, hub)
	deviceID := "never-registers"
	p := &Plugin{ID: "p", PackageName: "p", DisplayName: "P", Status: "running"}

	const sends = maxPendingUpdatesPerDevice * 3
	for i := 0; i < sends; i++ {
		// A changing value each time, so the no-op filter doesn't drop it.
		m.handleDeviceUpdate(p, deviceID, map[string]any{"count": i})
	}

	got := len(m.pendingUpdates[deviceID])
	if got != maxPendingUpdatesPerDevice {
		t.Errorf("buffer should be capped at %d, got %d", maxPendingUpdatesPerDevice, got)
	}

	// The retained entries must be the most recent ones, not the oldest.
	last := m.pendingUpdates[deviceID][got-1]
	if last["count"] != sends-1 {
		t.Errorf("newest entry not retained: last value = %v, want %d", last["count"], sends-1)
	}
}

// TestForgetDeviceStateClearsPendingUpdates checks the sweep: removing a
// device must release its buffered snapshots, the same way it already released
// the no-op diff cache.
func TestForgetDeviceStateClearsPendingUpdates(t *testing.T) {
	hub := &countingHub{}
	m, _ := newTestManagerForDeviceUpdates(t, hub)
	deviceID := "gone-1"
	p := &Plugin{ID: "p", PackageName: "p", DisplayName: "P", Status: "running"}

	m.handleDeviceUpdate(p, deviceID, map[string]any{"on": true})
	if len(m.pendingUpdates[deviceID]) == 0 {
		t.Fatal("precondition: expected a buffered update")
	}

	m.forgetDeviceState(deviceID)

	if _, ok := m.pendingUpdates[deviceID]; ok {
		t.Errorf("pendingUpdates[%q] survived forgetDeviceState", deviceID)
	}
	if _, ok := m.lastInboundState[deviceID]; ok {
		t.Errorf("lastInboundState[%q] survived forgetDeviceState", deviceID)
	}
}

func TestHandleDeviceUpdateSuppressesNoOp(t *testing.T) {
	hub := &countingHub{}
	m, reg := newTestManagerForDeviceUpdates(t, hub)
	deviceID := "cam-1"
	if err := reg.Save(&registry.Device{
		ID:       deviceID,
		Name:     "Cam",
		Type:     registry.TypeCamera,
		PluginID: "p",
		State:    map[string]any{"motion": false, "led": true},
	}); err != nil {
		t.Fatalf("save device: %v", err)
	}

	p := &Plugin{ID: "p", PackageName: "p", DisplayName: "P", Status: "running"}
	state := map[string]any{"motion": false, "led": true}

	m.handleDeviceUpdate(p, deviceID, state)
	m.handleDeviceUpdate(p, deviceID, state)
	m.handleDeviceUpdate(p, deviceID, state)

	if got := hub.deviceUpdateCount(); got != 1 {
		t.Fatalf("expected 1 broadcast (subsequent no-op updates suppressed); got %d", got)
	}
}

func TestHandleDeviceUpdateBroadcastsWhenStateChanges(t *testing.T) {
	hub := &countingHub{}
	m, reg := newTestManagerForDeviceUpdates(t, hub)
	deviceID := "cam-1"
	if err := reg.Save(&registry.Device{
		ID:       deviceID,
		Name:     "Cam",
		Type:     registry.TypeCamera,
		PluginID: "p",
		State:    map[string]any{"motion": false},
	}); err != nil {
		t.Fatalf("save device: %v", err)
	}

	p := &Plugin{ID: "p", PackageName: "p", DisplayName: "P", Status: "running"}

	m.handleDeviceUpdate(p, deviceID, map[string]any{"motion": false})
	m.handleDeviceUpdate(p, deviceID, map[string]any{"motion": false})
	m.handleDeviceUpdate(p, deviceID, map[string]any{"motion": true})
	m.handleDeviceUpdate(p, deviceID, map[string]any{"motion": true})
	m.handleDeviceUpdate(p, deviceID, map[string]any{"motion": false})

	if got := hub.deviceUpdateCount(); got != 3 {
		t.Fatalf("expected 3 broadcasts (false, true, false); got %d", got)
	}
}

func TestHandleDeviceUpdateCanonicalizesKeyOrder(t *testing.T) {
	// Govee-style plugins can send the same map with different key order
	// across cycles. Canonicalization (encoding/json sorts map keys) must
	// treat them as the same payload so we don't broadcast either.
	hub := &countingHub{}
	m, reg := newTestManagerForDeviceUpdates(t, hub)
	deviceID := "cam-1"
	if err := reg.Save(&registry.Device{
		ID:       deviceID,
		Name:     "Cam",
		Type:     registry.TypeCamera,
		PluginID: "p",
		State:    map[string]any{},
	}); err != nil {
		t.Fatalf("save device: %v", err)
	}

	p := &Plugin{ID: "p", PackageName: "p", DisplayName: "P", Status: "running"}

	m.handleDeviceUpdate(p, deviceID, map[string]any{"a": 1, "b": 2, "c": 3})
	m.handleDeviceUpdate(p, deviceID, map[string]any{"c": 3, "b": 2, "a": 1})

	if got := hub.deviceUpdateCount(); got != 1 {
		t.Fatalf("expected 1 broadcast (key order should be canonicalized); got %d", got)
	}
}

func TestHandleDeviceUpdateBuffersForUnknownDevice(t *testing.T) {
	hub := &countingHub{}
	m, _ := newTestManagerForDeviceUpdates(t, hub)
	p := &Plugin{ID: "p", PackageName: "p", DisplayName: "P", Status: "running"}

	// First update for an unregistered device is buffered (no cache yet).
	m.handleDeviceUpdate(p, "unregistered-id", map[string]any{"on": true})
	// Second update with a *different* payload is also buffered.
	// A *duplicate* payload would be suppressed by the no-op cache, so we
	// change the state to exercise the buffering path twice.
	m.handleDeviceUpdate(p, "unregistered-id", map[string]any{"on": true, "dim": 50})

	if got := hub.deviceUpdateCount(); got != 0 {
		t.Fatalf("buffered updates should not broadcast; got %d", got)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if got := len(m.pendingUpdates["unregistered-id"]); got != 2 {
		t.Fatalf("expected 2 buffered updates, got %d", got)
	}
}

func TestHandleDeviceUpdateEmptyStateIsNoOp(t *testing.T) {
	hub := &countingHub{}
	m, reg := newTestManagerForDeviceUpdates(t, hub)
	deviceID := "cam-1"
	if err := reg.Save(&registry.Device{
		ID:       deviceID,
		Name:     "Cam",
		Type:     registry.TypeCamera,
		PluginID: "p",
		State:    map[string]any{},
	}); err != nil {
		t.Fatalf("save device: %v", err)
	}

	p := &Plugin{ID: "p", PackageName: "p", DisplayName: "P", Status: "running"}
	m.handleDeviceUpdate(p, deviceID, map[string]any{})

	if got := hub.deviceUpdateCount(); got != 0 {
		t.Fatalf("empty state should not broadcast; got %d", got)
	}
}

func TestForgetDeviceStateClearsCache(t *testing.T) {
	hub := &countingHub{}
	m, reg := newTestManagerForDeviceUpdates(t, hub)
	deviceID := "cam-1"
	if err := reg.Save(&registry.Device{
		ID:       deviceID,
		Name:     "Cam",
		Type:     registry.TypeCamera,
		PluginID: "p",
		State:    map[string]any{"motion": false},
	}); err != nil {
		t.Fatalf("save device: %v", err)
	}

	p := &Plugin{ID: "p", PackageName: "p", DisplayName: "P", Status: "running"}
	state := map[string]any{"motion": false}
	m.handleDeviceUpdate(p, deviceID, state)
	m.handleDeviceUpdate(p, deviceID, state) // suppressed
	if got := hub.deviceUpdateCount(); got != 1 {
		t.Fatalf("expected 1 broadcast before forget; got %d", got)
	}

	m.forgetDeviceState(deviceID)
	m.handleDeviceUpdate(p, deviceID, state) // re-broadcasts after forget

	if got := hub.deviceUpdateCount(); got != 2 {
		t.Fatalf("expected 2 broadcasts after forget; got %d", got)
	}
}

func TestUpdate_FailureDoesNotLeavePluginInstalling(t *testing.T) {
	const pluginID = "stuck-update-plugin"
	m := testManagerWithInstallDir(t, t.TempDir())

	row := registry.PluginRow{ID: pluginID, PackageName: "doimus-test", DisplayName: "Test Plugin", Version: "1.0.0", Status: "stopped", Config: "{}", CreatedAt: time.Now()}
	if err := m.store.SavePluginRow(row); err != nil {
		t.Fatalf("SavePluginRow: %v", err)
	}
	m.plugins[pluginID] = &Plugin{ID: pluginID, PackageName: row.PackageName, Status: row.Status}

	if _, err := m.Update(pluginID); err == nil {
		t.Fatal("expected Update to fail when the plugin directory is missing")
	}
	if got := m.plugins[pluginID].Status; got != "error" {
		t.Fatalf("in-memory status = %q, want error", got)
	}
	if updated, err := m.store.GetPluginRow(pluginID); err != nil {
		t.Fatalf("GetPluginRow: %v", err)
	} else if updated.Status != "error" {
		t.Fatalf("stored status = %q, want error", updated.Status)
	}
}

// A disabled, stopped or erroring plugin still owns its devices: without a
// running sandbox the boot cleanup used to treat every one of them as an
// orphan and delete them, cascading away their timeline, samples, energy
// history and automations just because the plugin was not up. Only a device
// whose plugin record is gone (uninstalled) is an orphan.
func TestCleanupDevicesKeepsDevicesOfStoppedPlugin(t *testing.T) {
	hub := &countingHub{}
	m, reg := newTestManagerForDeviceUpdates(t, hub)

	// Installed but disabled: no sandbox entry.
	m.plugins["tuya"] = &Plugin{ID: "tuya", PackageName: "doimus-tuya", Enabled: false}
	// "gone" is not installed at all — its device is a real orphan.

	for id, pluginID := range map[string]string{
		"trv-disabled":      "tuya",
		"dropped-by-orphan": "gone",
	} {
		if err := reg.Save(&registry.Device{
			ID: id, Name: id, Type: registry.TypeSwitch, PluginID: pluginID,
			State: map[string]any{},
		}); err != nil {
			t.Fatalf("save %s: %v", id, err)
		}
	}

	m.cleanupDevices(time.Time{})

	if _, err := reg.GetByID("trv-disabled"); err != nil {
		t.Fatalf("a disabled plugin's device must not be deleted as an orphan: %v", err)
	}
	if _, err := reg.GetByID("dropped-by-orphan"); err == nil {
		t.Fatal("a device whose plugin is uninstalled must be removed")
	}

	// The stale sweep (threshold in the future) must leave it alone too: the
	// disabled plugin never mentioned anything this session.
	m.cleanupDevices(time.Now().Add(time.Hour))
	if _, err := reg.GetByID("trv-disabled"); err != nil {
		t.Fatalf("a disabled plugin's device must survive the stale sweep: %v", err)
	}
}

// A plugin that has mentioned no device this session is still discovering (or
// failing to start) — not dropping its devices. The stale sweep must wait for
// the plugin to prove it is alive before judging the devices it did not
// mention.
func TestCleanupDevicesSkipsStaleSweepForPluginThatHasNotRegistered(t *testing.T) {
	hub := &countingHub{}
	m, reg := newTestManagerForDeviceUpdates(t, hub)
	m.plugins["p"] = &Plugin{ID: "p", Enabled: true}
	m.sandboxes["p"] = &Sandbox{}

	if err := reg.Save(&registry.Device{
		ID: "device-1", Name: "One", Type: registry.TypeSwitch,
		PluginID: "p", State: map[string]any{},
	}); err != nil {
		t.Fatalf("save: %v", err)
	}

	// Nothing mentioned yet: the sweep skips the plugin.
	m.cleanupDevices(time.Now().Add(time.Hour))
	if _, err := reg.GetByID("device-1"); err != nil {
		t.Fatalf("must not sweep a plugin that has not registered anything: %v", err)
	}

	// Once the plugin mentions a device, an unmentioned one is a dropped device.
	m.noteSessionDevice("p", "some-other-device")
	m.cleanupDevices(time.Now().Add(time.Hour))
	if _, err := reg.GetByID("device-1"); err == nil {
		t.Fatal("a device the now-seen plugin never mentioned should be swept")
	}
}

// The post-update sweep waits for the plugin to register something before
// judging its devices: a slow or broken updated plugin must not lose them.
func TestSweepPluginStaleDevicesWaitsForFirstRegistration(t *testing.T) {
	hub := &countingHub{}
	m, reg := newTestManagerForDeviceUpdates(t, hub)
	m.plugins["p"] = &Plugin{ID: "p", Enabled: true}
	m.sandboxes["p"] = &Sandbox{}

	for _, id := range []string{"d-kept", "d-dropped"} {
		if err := reg.Save(&registry.Device{
			ID: id, Name: id, Type: registry.TypeSwitch,
			PluginID: "p", State: map[string]any{},
			CreatedAt: time.Now().Add(-time.Minute),
		}); err != nil {
			t.Fatalf("save %s: %v", id, err)
		}
	}

	updateStartedAt := time.Now()
	m.forgetPluginSessionDevices("p")

	// The updated plugin has not registered anything yet: nothing is swept.
	m.sweepPluginStaleDevices("p", updateStartedAt)
	for _, id := range []string{"d-kept", "d-dropped"} {
		if _, err := reg.GetByID(id); err != nil {
			t.Fatalf("%s must survive before the plugin registers anything: %v", id, err)
		}
	}

	// It registered one device: the other is genuinely dropped and swept.
	m.noteSessionDevice("p", "d-kept")
	m.sweepPluginStaleDevices("p", updateStartedAt)
	if _, err := reg.GetByID("d-kept"); err != nil {
		t.Fatalf("a re-registered device must survive: %v", err)
	}
	if _, err := reg.GetByID("d-dropped"); err == nil {
		t.Fatal("an unmentioned device must be swept once the plugin has registered")
	}
}

// Uninstalling a plugin removes its devices explicitly, while leaving other
// plugins' devices alone. The room memory outlives the delete so a reinstall
// gets the user's rooms back.
func TestRemoveDeletesPluginDevices(t *testing.T) {
	m := testManagerWithInstallDir(t, t.TempDir())
	m.plugins["p"] = &Plugin{ID: "p", PackageName: "doimus-test", Enabled: true}

	for _, d := range []*registry.Device{
		{ID: "d1", Name: "D1", Type: registry.TypeSwitch, PluginID: "p", Room: "Kitchen", State: map[string]any{}},
		{ID: "d2", Name: "D2", Type: registry.TypeSwitch, PluginID: "q", State: map[string]any{}},
	} {
		if err := m.reg.Save(d); err != nil {
			t.Fatalf("save %s: %v", d.ID, err)
		}
	}

	if err := m.Remove("p"); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if _, err := m.reg.GetByID("d1"); err == nil {
		t.Fatal("Remove must delete the plugin's devices")
	}
	if _, err := m.reg.GetByID("d2"); err != nil {
		t.Fatalf("another plugin's device must be untouched: %v", err)
	}
	room, _, err := m.store.RecalledDeviceRoom("d1")
	if err != nil || room != "Kitchen" {
		t.Fatalf("room memory after remove = %q (err %v), want Kitchen", room, err)
	}
}

// A reinstall mints a fresh plugin id for the same package. The room belongs
// to the user and the device id, so the replacement plugin registering the
// same device id gets the room back — the old owner is no longer installed.
func TestRoomMemoryRestoredAfterPluginReinstall(t *testing.T) {
	hub := &countingHub{}
	m, reg := newTestManagerForDeviceUpdates(t, hub)

	if err := reg.Save(&registry.Device{
		ID: "dev-reinstall", Name: "TRV", Type: registry.TypeThermostat,
		Room: "Kitchen", PluginID: "p-old", State: map[string]any{},
	}); err != nil {
		t.Fatalf("save: %v", err)
	}
	if err := reg.Delete("dev-reinstall"); err != nil {
		t.Fatalf("delete: %v", err)
	}

	// The new install has a new id; the old plugin row is gone.
	m.plugins["p-new"] = &Plugin{ID: "p-new", Enabled: true}

	incoming := &registry.Device{
		ID: "dev-reinstall", Name: "TRV", Type: registry.TypeThermostat, PluginID: "p-new",
	}
	m.restoreRemovedRoom(incoming, "p-new")
	if incoming.Room != "Kitchen" {
		t.Fatalf("room after reinstall = %q, want Kitchen", incoming.Room)
	}
}
