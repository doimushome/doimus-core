package plugin

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/doimus/backend/internal/permission"
	"github.com/doimus/backend/internal/registry"
)

// TestPermissions_NeverMarshalNull is the regression guard for the bug where a
// plugin that declared no permissions serialized as `"permissions": null`. The
// mobile app decodes the whole plugin list in one pass, so a single null made it
// discard every plugin and show an empty list.
func TestPermissions_NeverMarshalNull(t *testing.T) {
	// A zero-value Plugin has a nil Permissions field — the exact shape that used
	// to reach the wire during install, before permissions had been read.
	var p Plugin
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(b), `"permissions":null`) {
		t.Fatalf("zero-value Plugin marshalled to %s; permissions must be []", b)
	}

	var decoded struct {
		Permissions []permission.Permission `json:"permissions"`
	}
	if err := json.Unmarshal(b, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if decoded.Permissions == nil {
		t.Error("decoded permissions is nil; want an empty array")
	}
}

func TestPermissions_MarshalResolvedObjects(t *testing.T) {
	p := Plugin{Permissions: permission.Resolve([]string{"voice"})}
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	var decoded struct {
		Permissions []permission.Permission `json:"permissions"`
	}
	if err := json.Unmarshal(b, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(decoded.Permissions) != 1 {
		t.Fatalf("decoded %d permissions; want 1 (%s)", len(decoded.Permissions), b)
	}
	if got := decoded.Permissions[0].Key; got != "voice" {
		t.Errorf("Key = %q; want voice", got)
	}
	if decoded.Permissions[0].Label == "" {
		t.Error("Label is empty; the app renders this in its consent dialog")
	}
	// os_permission is snake_case in the app's model.
	if !strings.Contains(string(b), `"os_permission"`) {
		t.Errorf("marshalled permissions %s lacks os_permission", b)
	}
}

// A locally-registered plugin used to lose its declared permissions entirely,
// which is why the earlier assistant plugin reported none despite declaring "voice".
func TestRegisterLocalPlugins_ResolvesDeclaredPermissions(t *testing.T) {
	root := t.TempDir()
	installDir := t.TempDir()

	pluginDir := filepath.Join(root, "doimus-voice-test")
	if err := os.MkdirAll(pluginDir, 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	writePackageJSON(t, pluginDir, `{
		"name": "doimus-voice-test",
		"version": "0.1.0",
		"main": "index.js",
		"doimus": {"type": "native", "permissions": ["voice"]}
	}`)

	m := testManagerWithInstallDir(t, installDir)
	n, err := m.RegisterLocalPlugins(root)
	if err != nil {
		t.Fatalf("RegisterLocalPlugins: %v", err)
	}
	if n != 1 {
		t.Fatalf("registered = %d; want 1", n)
	}

	var got *Plugin
	m.mu.RLock()
	for _, p := range m.plugins {
		got = p
	}
	m.mu.RUnlock()
	if got == nil {
		t.Fatal("plugin was not registered")
	}
	if len(got.Permissions) != 1 || got.Permissions[0].Key != "voice" {
		t.Fatalf("Permissions = %+v; want the declared voice permission", got.Permissions)
	}
}

// A plugin declaring an unknown permission must still register in development —
// the hub logs the problem rather than refusing to load the plugin.
func TestRegisterLocalPlugins_ToleratesUnknownPermission(t *testing.T) {
	root := t.TempDir()
	installDir := t.TempDir()

	pluginDir := filepath.Join(root, "doimus-bad-perm")
	if err := os.MkdirAll(pluginDir, 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	writePackageJSON(t, pluginDir, `{
		"name": "doimus-bad-perm",
		"version": "0.1.0",
		"doimus": {"type": "native", "permissions": ["teleport"]}
	}`)

	m := testManagerWithInstallDir(t, installDir)
	n, err := m.RegisterLocalPlugins(root)
	if err != nil {
		t.Fatalf("RegisterLocalPlugins: %v", err)
	}
	if n != 1 {
		t.Fatalf("registered = %d; want 1", n)
	}

	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, p := range m.plugins {
		if p.Permissions == nil {
			t.Fatal("Permissions is nil; must be a non-nil empty slice")
		}
		if len(p.Permissions) != 0 {
			t.Errorf("Permissions = %+v; want none applied", p.Permissions)
		}
	}
}

// Permissions must survive a store round-trip as keys, so a restart cannot turn
// a declared permission into null.
func TestPermissions_StoreRoundTripAsKeys(t *testing.T) {
	store := newTestStore(t)
	perms := permission.Resolve([]string{"voice", "camera"})
	keys, err := json.Marshal(permission.Keys(perms))
	if err != nil {
		t.Fatalf("marshal keys: %v", err)
	}
	if string(keys) != `["voice","camera"]` {
		t.Fatalf("persisted keys = %s; want [\"voice\",\"camera\"]", keys)
	}

	row := registry.PluginRow{
		ID:          "p1",
		PackageName: "doimus-test",
		DisplayName: "Test",
		Version:     "1.0.0",
		Source:      "local",
		Status:      "stopped",
		Enabled:     true,
		Config:      "{}",
		Permissions: string(keys),
	}
	if err := store.SavePluginRow(row); err != nil {
		t.Fatalf("SavePluginRow: %v", err)
	}
	got, err := store.GetPluginRow("p1")
	if err != nil {
		t.Fatalf("GetPluginRow: %v", err)
	}
	resolved := permission.Resolve(permission.KeysFromJSON(got.Permissions))
	if len(resolved) != 2 || resolved[0].Key != "voice" || resolved[1].Key != "camera" {
		t.Fatalf("round-tripped permissions = %+v; want voice+camera", resolved)
	}
}

// writePackageJSON writes a plugin manifest into dir.
func writePackageJSON(t *testing.T, dir, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(body), 0644); err != nil {
		t.Fatalf("write package.json: %v", err)
	}
}
