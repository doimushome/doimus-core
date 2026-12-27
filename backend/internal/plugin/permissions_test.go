package plugin

import (
	"encoding/json"
	"log/slog"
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

// The camera capability must be enforced on the Go side of the sandbox
// boundary: plugin code shares the Node process with the runner, so a plugin
// that did not declare "camera" can bypass the runner's check by writing
// protocol messages directly. Camera payloads must be dropped at the hub.
func TestPermissions_CameraGateIsEnforcedInGo(t *testing.T) {
	tmpDir := t.TempDir()
	payload := []byte{0xff, 0xd8, 0xff, 0xdb}
	payloadPath := filepath.Join(tmpDir, "frame.bin")
	if err := os.WriteFile(payloadPath, payload, 0o600); err != nil {
		t.Fatalf("write payload: %v", err)
	}

	frames := NewMJPEGStore()
	images := NewImageStore(tmpDir)
	var warnings []string
	var webrtcRelayed bool
	s := &Sandbox{
		cfg: SandboxConfig{
			PluginID:    "plugin-1",
			Permissions: []string{"devices:read"}, // no camera
			Log:         slog.New(slog.DiscardHandler),
			FrameStore:  frames,
			ImageStore:  images,
			OnWarning: func(_ string, code, msg string) {
				warnings = append(warnings, code+": "+msg)
			},
			OnWebrtcSignaling: func(string, string, json.RawMessage) { webrtcRelayed = true },
		},
		tmpDir: tmpDir,
	}

	s.handleMessage(incomingMessage{Type: "mjpeg_frame", DeviceID: "cam-1", CameraID: "main", JpegPath: payloadPath})
	if got := frames.LatestFrame("plugin-1", "cam-1"); got != nil {
		t.Fatalf("mjpeg frame stored without camera permission: %v", got)
	}
	s.handleMessage(incomingMessage{Type: "image", DeviceID: "cam-1", ImageKey: "snapshot_latest", ImagePath: payloadPath})
	if data, _ := images.LatestImage("plugin-1", "cam-1", "snapshot_latest"); data != nil {
		t.Fatal("image stored without camera permission")
	}
	s.handleMessage(incomingMessage{Type: "webrtc_signaling", DeviceID: "cam-1", WebrtcSignaling: json.RawMessage(`{"type":"offer"}`)})
	if webrtcRelayed {
		t.Fatal("webrtc signaling relayed without camera permission")
	}
	if len(warnings) != 3 {
		t.Fatalf("expected 3 permission_denied warnings, got %v", warnings)
	}
	for _, w := range warnings {
		if !strings.HasPrefix(w, "permission_denied:") {
			t.Fatalf("unexpected warning %q", w)
		}
	}

	// A plugin that declares the capability keeps working.
	allowed := &Sandbox{
		cfg: SandboxConfig{
			PluginID:    "plugin-2",
			Permissions: []string{"camera"},
			Log:         slog.New(slog.DiscardHandler),
			FrameStore:  frames,
		},
		tmpDir: tmpDir,
	}
	if err := os.WriteFile(payloadPath, payload, 0o600); err != nil {
		t.Fatalf("rewrite payload: %v", err)
	}
	allowed.handleMessage(incomingMessage{Type: "mjpeg_frame", DeviceID: "cam-2", CameraID: "main", JpegPath: payloadPath})
	if got := frames.LatestFrame("plugin-2", "cam-2"); got == nil {
		t.Fatal("mjpeg frame dropped for a plugin that declared camera")
	}
}

// A plugin whose installed manifest adds a permission must have the stored set
// refreshed when the sandbox starts. Before this, permissions were only
// refreshed on update, so a plugin updated under an older hub kept the stale
// set (and api.notify was denied) until it was updated or reinstalled.
func TestRefreshPluginPermissions_AddsDeclaredCapability(t *testing.T) {
	installDir := t.TempDir()
	pluginDir := filepath.Join(installDir, "doimus-notify-test")
	if err := os.MkdirAll(pluginDir, 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	writePackageJSON(t, pluginDir, `{
		"name": "doimus-notify-test",
		"version": "0.2.0",
		"doimus": {"type": "native", "permissions": ["devices:read", "notifications"]}
	}`)

	m := testManagerWithInstallDir(t, installDir)
	stale := permission.Resolve([]string{"devices:read", "devices:write"})
	staleJSON, _ := json.Marshal(permission.Keys(stale))
	if err := m.store.SavePluginRow(registry.PluginRow{
		ID:          "p1",
		PackageName: "doimus-notify-test",
		DisplayName: "doimus-notify-test",
		Version:     "0.1.2",
		Source:      "git",
		Status:      "running",
		Enabled:     true,
		Config:      "{}",
		Permissions: string(staleJSON),
	}); err != nil {
		t.Fatalf("SavePluginRow: %v", err)
	}
	p := &Plugin{ID: "p1", PackageName: "doimus-notify-test", Permissions: stale}
	m.plugins[p.ID] = p

	m.refreshPluginPermissions(p)

	keys := permission.Keys(p.Permissions)
	if !samePermissionSet(keys, []string{"devices:read", "notifications"}) {
		t.Fatalf("in-memory permissions = %v; want the manifest's declared set", keys)
	}
	row, err := m.store.GetPluginRow("p1")
	if err != nil {
		t.Fatalf("GetPluginRow: %v", err)
	}
	if got := permission.KeysFromJSON(row.Permissions); !samePermissionSet(got, []string{"devices:read", "notifications"}) {
		t.Fatalf("stored permissions = %v; want the manifest's declared set", got)
	}
}

// An invalid manifest permission declaration must leave the stored set intact
// rather than stripping capabilities the running plugin was granted.
func TestRefreshPluginPermissions_InvalidManifestKeepsStoredSet(t *testing.T) {
	installDir := t.TempDir()
	pluginDir := filepath.Join(installDir, "doimus-bad-perm")
	if err := os.MkdirAll(pluginDir, 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	writePackageJSON(t, pluginDir, `{
		"name": "doimus-bad-perm",
		"version": "0.2.0",
		"doimus": {"type": "native", "permissions": ["teleport"]}
	}`)

	m := testManagerWithInstallDir(t, installDir)
	stored := permission.Resolve([]string{"devices:read"})
	storedJSON, _ := json.Marshal(permission.Keys(stored))
	if err := m.store.SavePluginRow(registry.PluginRow{
		ID:          "p2",
		PackageName: "doimus-bad-perm",
		DisplayName: "doimus-bad-perm",
		Version:     "0.1.2",
		Source:      "git",
		Status:      "running",
		Enabled:     true,
		Config:      "{}",
		Permissions: string(storedJSON),
	}); err != nil {
		t.Fatalf("SavePluginRow: %v", err)
	}
	p := &Plugin{ID: "p2", PackageName: "doimus-bad-perm", Permissions: stored}

	m.refreshPluginPermissions(p)

	if got := permission.Keys(p.Permissions); len(got) != 1 || got[0] != "devices:read" {
		t.Fatalf("permissions = %v; want the stored set preserved on invalid manifest", got)
	}
}

// writePackageJSON writes a plugin manifest into dir.
func writePackageJSON(t *testing.T, dir, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(body), 0644); err != nil {
		t.Fatalf("write package.json: %v", err)
	}
}
