package plugin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/doimus/backend/internal/automation"
	"github.com/doimus/backend/internal/crypto"
	"github.com/doimus/backend/internal/permission"
	"github.com/doimus/backend/internal/registry"
	"github.com/gofiber/fiber/v2"
)

// packageNameRe validates plugin directory names to prevent path traversal and shell injection.
var packageNameRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._/-]*$`)

// Install-request errors the caller got wrong, so the API can answer 400 rather
// than reporting a server fault. Note packageNameRe rejects a leading "@": a
// package name is the directory the plugin is cloned into, never an npm scope.
var (
	ErrInvalidPackageName     = errors.New("invalid plugin name")
	ErrInvalidRepositoryURL   = errors.New("invalid repository URL")
	ErrPluginWebNotConfigured = errors.New("plugin does not declare a web UI")
	ErrPluginWebUnavailable   = errors.New("plugin web UI is not running")
)

func validatePackageName(name string) error {
	if !packageNameRe.MatchString(name) {
		return fmt.Errorf("%w: %q", ErrInvalidPackageName, name)
	}
	return nil
}

// gitURLRe validates the marketplace git repository URL scheme. Only https is
// accepted so an authenticated caller cannot point `git clone` at a local path
// (file://) or an internal SSH host (git@host:...).
var gitURLRe = regexp.MustCompile(`^https://[a-zA-Z0-9@:./_~#-]+$`)

// localGitURLRe matches file:// URLs, accepted only when DOIMUS_ALLOW_LOCAL_GIT=1
// (local development and tests).
var localGitURLRe = regexp.MustCompile(`^file://[a-zA-Z0-9@:./_~#-]+$`)

// validateGitURL checks that a repository URL is well-formed and safe.
func validateGitURL(url string) error {
	if gitURLRe.MatchString(url) {
		return nil
	}
	if os.Getenv("DOIMUS_ALLOW_LOCAL_GIT") == "1" && localGitURLRe.MatchString(url) {
		return nil
	}
	return fmt.Errorf("%w: %q (only https:// is allowed)", ErrInvalidRepositoryURL, url)
}

// pluginPackage is the subset of a plugin's package.json the manager reads.
type pluginPackage struct {
	Version string `json:"version"`
	Doimus  *struct {
		Permissions []string                `json:"permissions"`
		OAuth       *registry.OAuthProvider `json:"oauth"`
		Setup       *PluginSetup            `json:"setup"`
		// Actions the plugin exposes so the app can offer them (e.g. a per-device
		// "Refresh"). Declared so a client can render the control without
		// hardcoding a plugin id or an action name.
		Actions []PluginAction `json:"actions"`
		// TestAction names the plugin action that verifies the current config —
		// e.g. "testConfig" — and is what the app's "Test connection" button
		// calls through the hub. Empty means the plugin offers no test.
		TestAction string         `json:"test_action"`
		Web        *PluginWebSpec `json:"web"`
	} `json:"doimus"`
}

// PluginWebSpec declares a plugin-hosted web UI that the hub proxies on its own
// port under /web/<package>/ — no extra published port is needed.
type PluginWebSpec struct {
	Port      int    `json:"port"`
	PortField string `json:"port_field,omitempty"`
}

// PluginSetup declares a plugin's setup flow. A plugin that declares one gets
// the hub's setup page (opened from the app) instead of having to build its own
// UI: the page starts the link (collecting a value only if Param names one),
// offers a one-tap hand-off to the vendor app, renders whatever QR the status
// action reports as a fallback, and polls until it is linked.
//
// The status action must return an object with `state` ("waiting" | "linked" |
// "timeout" | "error"), an optional `error` message, and — while waiting — a
// `qr` string.
type PluginSetup struct {
	StartAction  string `json:"start_action"`
	StatusAction string `json:"status_action"`
	Prompt       string `json:"prompt"`
	Param        string `json:"param"`
	ParamLabel   string `json:"param_label"`
	// Fields renders a generic credential form instead of the QR/app
	// handoff. Each field is submitted as a named action param. The page
	// posts the StartAction with the form values; when the result carries
	// needsCode, it shows the CodeAction's code field and posts there.
	// Used by plugins whose vendor has no scannable link (e.g. Ring's
	// email/password grant).
	Fields      []SetupField `json:"fields,omitempty"`
	CodeAction  string       `json:"code_action,omitempty"`
	SubmitLabel string       `json:"submit_label,omitempty"`
	// AppName is the vendor app the page hands off to (e.g. "Smart Life"). It
	// names the one-tap button and the copy around it. Empty renders "the app".
	AppName string `json:"app_name"`
	// AppSchemes are URL schemes to try, in order, for the one-tap hand-off
	// (e.g. ["smartlife", "tuyaSmart"]). The page builds each URL from the QR
	// payload's own "<scheme>--<path>" form.
	AppSchemes []string `json:"app_schemes"`
	// Steps are the short, ordered instructions shown with the QR fallback.
	Steps []string `json:"steps"`
}

// SetupField is one input on a form-mode setup page.
type SetupField struct {
	Name         string `json:"name"`
	Label        string `json:"label,omitempty"`
	Type         string `json:"type,omitempty"` // text | password | code
	Placeholder  string `json:"placeholder,omitempty"`
	Autocomplete string `json:"autocomplete,omitempty"`
}

// PluginAction is one action a plugin declares in its manifest's `doimus`
// block, so a client can offer it generically. Scope says what the action acts
// on: "device" means the caller passes a `deviceId` in the action params;
// anything else (or empty) is plugin-scoped.
type PluginAction struct {
	Name  string `json:"name"`
	Label string `json:"label,omitempty"`
	Scope string `json:"scope,omitempty"`
}

// manifestActions reads the actions a plugin declares, or nil when it declares
// none (or its manifest cannot be read).
func (m *Manager) manifestActions(packageName string) []PluginAction {
	pkg, err := m.readPackageJSON(packageName)
	if err != nil || pkg.Doimus == nil {
		return nil
	}
	return pkg.Doimus.Actions
}

// readPackageJSON reads and parses an installed plugin's package.json.
//
// The result is cached against the file's size and mtime, because this is read
// on request paths: GetAll() calls it once per installed plugin, and GetAll is
// hit by every WebSocket connect, every /metrics scrape and the plugin list
// endpoint. Without the cache each of those did N blocking file reads and JSON
// parses, on storage that is an SD card on the target hardware. Keying on
// size+mtime means a plugin update (git pull) invalidates naturally.
func (m *Manager) readPackageJSON(packageName string) (*pluginPackage, error) {
	if err := validatePackageName(packageName); err != nil {
		return nil, err
	}
	dir := packageName
	path := filepath.Join(m.installDir, dir, "package.json")

	fi, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("stat package.json: %w", err)
	}
	key := packageJSONCacheKey{size: fi.Size(), mod: fi.ModTime()}

	if cached, ok := m.pkgJSONCache.Load(packageName); ok {
		if e, ok := cached.(packageJSONCacheEntry); ok && e.key == key {
			return e.pkg, nil
		}
	}

	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read package.json: %w", err)
	}
	var pkg pluginPackage
	if err := json.Unmarshal(data, &pkg); err != nil {
		return nil, fmt.Errorf("parse package.json: %w", err)
	}
	m.pkgJSONCache.Store(packageName, packageJSONCacheEntry{key: key, pkg: &pkg})
	return &pkg, nil
}

// WebTarget resolves the loopback port a running plugin's declared web UI
// listens on. The port comes from the manifest unless the plugin config
// overrides it through doimus.web.port_field.
func (m *Manager) WebTarget(packageName string) (int, error) {
	pkg, err := m.readPackageJSON(packageName)
	if err != nil {
		return 0, ErrInvalidPackageName
	}
	if pkg == nil || pkg.Doimus == nil || pkg.Doimus.Web == nil || pkg.Doimus.Web.Port < 1 || pkg.Doimus.Web.Port > 65535 {
		return 0, ErrPluginWebNotConfigured
	}
	port := pkg.Doimus.Web.Port
	field := pkg.Doimus.Web.PortField
	m.mu.RLock()
	defer m.mu.RUnlock()
	var p *Plugin
	for _, candidate := range m.plugins {
		if candidate.PackageName == packageName {
			p = candidate
			break
		}
	}
	if p == nil {
		return 0, ErrPluginWebNotConfigured
	}
	if field != "" && p.Config != nil {
		if n, ok := webPortNumber(p.Config[field]); ok && n >= 1 && n <= 65535 {
			port = n
		}
	}
	if !p.Enabled || p.Status != "running" {
		return 0, ErrPluginWebUnavailable
	}
	return port, nil
}

func webPortNumber(value any) (int, bool) {
	switch v := value.(type) {
	case int:
		return v, true
	case int64:
		return int(v), true
	case float64:
		return int(v), v == float64(int(v))
	case json.Number:
		n, err := v.Int64()
		return int(n), err == nil
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(v))
		return n, err == nil
	default:
		return 0, false
	}
}

// readPluginPermissions reads the permissions array from a plugin's
// package.json doimus block, validates it against the allowlist, and resolves
// it to the metadata the API exposes. Returns an empty slice when the plugin
// declares no permissions.
func (m *Manager) readPluginPermissions(packageName string) ([]permission.Permission, error) {
	pkg, err := m.readPackageJSON(packageName)
	if err != nil {
		return nil, err
	}
	if pkg.Doimus == nil || len(pkg.Doimus.Permissions) == 0 {
		return []permission.Permission{}, nil
	}
	keys, err := permission.Valid(pkg.Doimus.Permissions)
	if err != nil {
		return nil, err
	}
	return permission.Resolve(keys), nil
}

// refreshPluginPermissions reconciles p.Permissions with the permissions
// declared by the plugin's installed package.json. Permissions are snapshotted
// at install/update, so a plugin that gained a capability while the hub was
// older (or a local plugin whose manifest changed) would otherwise keep the
// stale set and have the capability silently denied. A manifest read error or
// invalid declaration leaves the stored set untouched.
func (m *Manager) refreshPluginPermissions(p *Plugin) {
	if p == nil {
		return
	}
	fresh, err := m.readPluginPermissions(p.PackageName)
	if err != nil {
		m.log.Warn("could not refresh plugin permissions from manifest; keeping stored set",
			"plugin_id", p.ID,
			"error", err,
		)
		return
	}
	if samePermissionSet(permission.Keys(p.Permissions), permission.Keys(fresh)) {
		return
	}
	permJSON, _ := json.Marshal(permission.Keys(fresh))
	if err := m.store.SetPluginPermissions(p.ID, string(permJSON)); err != nil {
		m.log.Warn("failed to persist refreshed plugin permissions",
			"plugin_id", p.ID,
			"error", err,
		)
		return
	}
	m.mu.Lock()
	p.Permissions = fresh
	m.mu.Unlock()
}

// samePermissionSet reports whether two permission key lists contain the same
// set of keys, ignoring order.
func samePermissionSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	seen := make(map[string]struct{}, len(a))
	for _, key := range a {
		seen[key] = struct{}{}
	}
	for _, key := range b {
		if _, ok := seen[key]; !ok {
			return false
		}
	}
	return true
}

// Permissions is the set of capabilities a plugin declares. It always encodes as
// a JSON array, never null: clients decode the entire plugin list in one go, so a
// single null here once blanked every plugin in the app. Encoding rather than
// remembering to initialize each construction site makes that unrepresentable.
type Permissions []permission.Permission

func (p Permissions) MarshalJSON() ([]byte, error) {
	if p == nil {
		return []byte("[]"), nil
	}
	return json.Marshal([]permission.Permission(p))
}

// Plugin is the in-memory representation of an installed plugin.
type Plugin struct {
	ID           string         `json:"id"`
	PackageName  string         `json:"package_name"`
	Repository   string         `json:"repository"`
	DisplayName  string         `json:"display_name"`
	Version      string         `json:"version"`
	Source       string         `json:"source"`  // git | url — how the plugin was installed
	Status       string         `json:"status"`  // running | stopped | error | installing
	Enabled      bool           `json:"enabled"` // false = disabled (installed but sandbox stopped, not started on boot)
	Config       map[string]any `json:"config"`
	DeviceCount  int            `json:"device_count"`
	RestartCount int            `json:"restart_count"`
	Permissions  Permissions    `json:"permissions"`
	// Actions are the actions this plugin's manifest declares, so a client can
	// offer them (e.g. a device-scoped "Refresh") without hardcoding them.
	Actions      []PluginAction `json:"actions,omitempty"`
	ErrorMessage string         `json:"error_message,omitempty"`
	WarningCode  string         `json:"warning_code,omitempty"`    // structured warning identifier (e.g. "tuya_api_not_subscribed")
	WarningMsg   string         `json:"warning_message,omitempty"` // user-facing warning text
	LastCrash    time.Time      `json:"-"`                         // resets RestartCount after stable uptime
	LastStarted  time.Time      `json:"-"`                         // when the plugin was last started (for uptime tracking)

	// schemaPath is this plugin's config.schema.json, used to redact secret
	// values when the plugin is serialised. Unexported and read without the
	// manager lock so MarshalJSON can never deadlock.
	schemaPath string
}

// maxPendingUpdatesPerDevice bounds how many state snapshots are buffered for a
// device that a plugin reports before it has registered. Well above any real
// burst (a device registering late receives a handful), but finite: without it
// the buffer is a per-message heap leak for any id that never registers.
const maxPendingUpdatesPerDevice = 32

// packageJSONCacheKey identifies a package.json revision. Size plus mtime is
// enough here: a plugin update replaces the file wholesale, and a same-size
// same-mtime edit is not a case that occurs in practice.
type packageJSONCacheKey struct {
	size int64
	mod  time.Time
}

type packageJSONCacheEntry struct {
	key packageJSONCacheKey
	pkg *pluginPackage
}

// Manager owns the lifecycle of all plugin sandboxes.
type Manager struct {
	mu               sync.RWMutex
	plugins          map[string]*Plugin
	sandboxes        map[string]*Sandbox
	store            *registry.Store
	reg              *registry.Registry
	hub              automation.EventBroadcaster
	nodePath         string
	installDir       string
	localPluginsRoot string // where locally developed repos live (dev only)
	dataDir          string
	// installDeps installs a plugin's JS dependencies. A seam so the tests
	// can assert the layout without running npm.
	installDeps         func(pluginDir string, pinned bool) ([]byte, error)
	nodeHeapMB          int // per-plugin V8 old-space cap; 0 = package default
	nodeSemiSpaceMB     int // per-plugin V8 young semi-space cap; 0 = disabled
	nodeOptimizeForSize bool
	log                 *slog.Logger
	pendingUpdates      map[string][]map[string]any // deviceID → buffered state updates received before registration
	lastErrorRestart    map[string]time.Time        // pluginID → last error-triggered restart time
	pkgJSONCache        sync.Map                    // packageName → packageJSONCacheEntry (parsed package.json, keyed on size+mtime)
	FrameStore          *MJPEGStore                 // shared MJPEG frame store for camera plugins
	ImageStore          *ImageStore                 // shared static image store for device images
	updateMu            sync.Mutex                  // serializes plugin updates to prevent concurrent git pulls
	updateCheckMu       sync.Mutex                  // guards updateChecks (see update_check.go)
	updateChecks        map[string]updateCheckEntry // pluginID → cached remote-HEAD comparison

	// lastInboundState caches the canonical JSON of the most recent state payload
	// received from a plugin, keyed by deviceID. Used to short-circuit
	// device_update messages whose payload hasn't actually changed — most
	// plugins poll on a timer and re-send the same state, which used to
	// trigger a WS broadcast + downstream mobile re-fetches every cycle.
	lastInboundState   map[string]string
	lastInboundStateMu sync.Mutex

	// sessionDevices holds every device ID a plugin has mentioned — registered
	// or updated — since this hub process started. The stale-device sweep
	// deletes a device only when its owning plugin never mentioned it in this
	// session, which is the actual "the plugin no longer has it" signal. A
	// wall-clock threshold cannot express that: a camera discovered on the
	// LAN 16s after boot was deleted by the 15s sweep and re-registered a
	// second later, losing its room assignment and history.
	sessionDevices   map[string]bool
	sessionPlugins   map[string]bool
	sessionDevicesMu sync.Mutex

	// removedRooms holds the room assignments of devices the stale sweep
	// deleted, so a plugin that registers the same id moments later gets its
	// user-assigned room back instead of a blank one.
	removedRooms   map[string]removedDeviceRoom
	removedRoomsMu sync.Mutex

	// commandBudget rate-limits cross-plugin actuations per source plugin
	// (see takeCommandToken): legitimate 1 Hz loops fit; runaway loops get
	// throttled instead of thrashing the registry for every other plugin.
	commandBudget   map[string]*commandTokens
	commandBudgetMu sync.Mutex

	// logWriter persists plugin log lines asynchronously (see log_persist.go),
	// so a log line survives an app restart.
	logWriter *pluginLogWriter

	// commandStats counts command deliveries per plugin for health and metrics.
	commandStatsMu sync.Mutex
	commandStats   map[string]*commandStat

	// stopping is set by StopAll so plugin exits during hub shutdown do not
	// schedule crash restarts.
	stopping bool

	// notifier delivers plugin-initiated push notifications (api.notify). Wired
	// at startup to the push relay; nil means plugin notifications are dropped.
	notifierMu sync.RWMutex
	notifier   func(pluginID, title, body string, data map[string]string)

	// pendingPushActions maps a plugin notification button's one-shot token to
	// the plugin action it runs. Guarded by pushActionMu.
	pushActionMu       sync.Mutex
	pendingPushActions map[string]pendingPluginPushAction
}

type pendingPluginPushAction struct {
	pluginID  string
	action    string
	params    map[string]any
	expiresAt time.Time
}

// notificationActionButton is the client-facing button shape the push relay
// renders; the token is opaque and resolved by ConsumePushAction.
type notificationActionButton struct {
	Title string `json:"title"`
	Token string `json:"token"`
}

// commandStat is one plugin's command delivery counters.
type commandStat struct {
	sent      uint64
	failed    uint64
	lastError string
	lastAt    time.Time
}

const (
	commandBurst        = 60.0
	commandRefillPerSec = 2.0

	// staleRoomMemory bounds how long a deleted device's room is kept for a
	// late re-registration. The sweep runs once at boot, so the plugin needs
	// only minutes; an old room must not be resurrected on an unrelated device.
	staleRoomMemory = 10 * time.Minute

	// Plugin notification actions are single-use and time-bounded, mirroring the
	// automation push-action policy. A plugin may request a shorter or longer
	// TTL (e.g. an away prompt that auto-resolves hours later) within the cap.
	defaultPluginPushActionTTL   = time.Hour
	maxPluginPushActionTTL       = 24 * time.Hour
	maxPluginNotificationActions = 2
)

type removedDeviceRoom struct {
	PluginID  string
	Room      string
	RemovedAt time.Time
}

type commandTokens struct {
	tokens   float64
	last     time.Time
	warnedAt time.Time
}

const (
	// pluginStartupTimeout bounds how long the hub waits for the runner to
	// confirm a plugin loaded before treating the start as failed.
	pluginStartupTimeout = 20 * time.Second
	// pluginHeartbeatTimeout is how long a running plugin may go without a
	// memory sample from the runner before it is treated as unresponsive. The
	// runner reports every 30s; a blocked event loop stops the timer.
	pluginHeartbeatTimeout = 2 * time.Minute
	// maxPluginRestarts caps consecutive automatic restarts. A plugin that
	// keeps failing is left in error with a warning instead of restarting
	// forever.
	maxPluginRestarts = 10
	// commandAckTimeout bounds how long a forwarded command waits for the
	// plugin's acknowledgement (logged/counted asynchronously).
	commandAckTimeout = 30 * time.Second
)

// crashBackoff returns the restart delay for a given restart count (1-based).
// Exponential backoff, doubled per crash and capped at 2 minutes:
// 10s → 20s → 40s → 80s → 120s. A crash count reset after 10 minutes of stable
// uptime puts the next crash back at the first rung.
func crashBackoff(n int) time.Duration {
	d := 5 * time.Second
	for i := 0; i < n && d < 120*time.Second; i++ {
		d *= 2
	}
	if d > 120*time.Second {
		d = 120 * time.Second
	}
	return d
}

// handlePluginFailure records a crash or unresponsive plugin and schedules an
// automatic restart with backoff. After maxPluginRestarts consecutive failures
// the plugin is left in error with a surfaced warning instead of looping.
func (m *Manager) handlePluginFailure(pluginID, errMsg, kind string) {
	m.mu.RLock()
	stopping := m.stopping
	m.mu.RUnlock()
	if stopping {
		m.log.Debug("ignoring plugin failure during shutdown",
			"plugin_id", pluginID, "reason", kind, "error", errMsg)
		return
	}
	m.log.Error("plugin sandbox "+kind, "plugin_id", pluginID, "error", errMsg)
	m.setStatus(pluginID, "error", errMsg)

	now := time.Now()
	m.mu.Lock()
	current, stillExists := m.plugins[pluginID]
	restartCount := 0
	capped := false
	if stillExists {
		// Reset the restart count if the plugin ran stably for 10+ minutes.
		// A zero LastCrash (first failure after boot, where the persisted count
		// was reloaded from disk) must NOT reset it or crash-loop protection is
		// lost across hub restarts.
		if !current.LastCrash.IsZero() && now.Sub(current.LastCrash) > 10*time.Minute {
			current.RestartCount = 0
		}
		if current.RestartCount >= maxPluginRestarts {
			capped = true
			restartCount = current.RestartCount
		} else {
			current.RestartCount++
			current.LastCrash = now
			restartCount = current.RestartCount
		}
		delete(m.sandboxes, pluginID)
	}
	m.mu.Unlock()

	if !stillExists {
		return
	}
	if err := m.store.SetPluginRestartCount(pluginID, restartCount); err != nil {
		m.log.Warn("failed to persist plugin restart count", "plugin_id", pluginID, "error", err)
	}
	if capped {
		m.log.Error("plugin restart limit reached; automatic restart paused",
			"plugin_id", pluginID, "restart_count", restartCount)
		m.setStatus(pluginID, "error",
			fmt.Sprintf("%s; restart limit reached (%d) — restart the plugin manually", errMsg, restartCount))
		m.setWarning(pluginID, "plugin_restart_limit",
			fmt.Sprintf("Plugin failed %d times in a row; automatic restarts are paused. Restart it manually after checking the logs.", restartCount))
		return
	}

	delay := crashBackoff(restartCount)
	m.log.Info("restarting "+kind+" plugin",
		"plugin_id", pluginID,
		"restart_count", restartCount,
		"backoff", delay)

	time.AfterFunc(delay, func() {
		m.mu.RLock()
		latest := m.plugins[pluginID]
		m.mu.RUnlock()

		// Plugin may have been disabled while the backoff was pending.
		if latest == nil || !latest.Enabled {
			return
		}

		m.setStatus(pluginID, "stopped", "")
		if err2 := m.startPlugin(latest); err2 != nil {
			m.log.Error("plugin restart failed", "plugin_id", pluginID, "error", err2)
			return
		}
		m.hub.Broadcast("plugin_restarted", map[string]any{
			"plugin_id":     pluginID,
			"restart_count": restartCount,
		})
	})
}

// clearRestartLimitWarning removes the pause warning once a plugin is running
// again (manual restart, re-enable, or a successful boot start).
func (m *Manager) clearRestartLimitWarning(pluginID string) {
	m.mu.RLock()
	p := m.plugins[pluginID]
	code := ""
	if p != nil {
		code = p.WarningCode
	}
	m.mu.RUnlock()
	if code == "plugin_restart_limit" {
		m.setWarning(pluginID, "", "")
	}
}

// StartLivenessMonitor watches running plugins for a stalled Node event loop.
// The runner reports a memory sample every 30s; a plugin that stops reporting
// is treated as unresponsive and restarted. Call once from main after plugins
// start. No-op in tests that never call it.
func (m *Manager) StartLivenessMonitor() {
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for range ticker.C {
			m.checkPluginLiveness()
		}
	}()
}

func (m *Manager) checkPluginLiveness() {
	type running struct {
		id      string
		sb      *Sandbox
		started time.Time
	}
	m.mu.RLock()
	entries := make([]running, 0, len(m.sandboxes))
	for id, sb := range m.sandboxes {
		started := time.Time{}
		if p, ok := m.plugins[id]; ok && p != nil {
			started = p.LastStarted
		}
		entries = append(entries, running{id: id, sb: sb, started: started})
	}
	m.mu.RUnlock()

	now := time.Now()
	for _, e := range entries {
		if e.sb == nil {
			continue
		}
		host := e.sb.hostRef()
		if host == nil {
			continue
		}
		host.SampleCPU()
		_, _, _, _, _, at := host.MemSample()
		last := at
		if last.IsZero() {
			last = e.started
		}
		if last.IsZero() || now.Sub(last) <= pluginHeartbeatTimeout {
			continue
		}
		m.log.Error("plugin unresponsive: no heartbeat",
			"plugin_id", e.id,
			"last_heartbeat", last,
			"timeout", pluginHeartbeatTimeout)
		e.sb.Stop()
		m.handlePluginFailure(e.id,
			fmt.Sprintf("plugin unresponsive for %s (no heartbeat)", now.Sub(last).Round(time.Second)),
			"unresponsive")
	}
}

// restartOnLogPatterns are error patterns in plugin log output that trigger a sandbox
// restart. This handles cases where the plugin is stuck in a permanent failure state
// that only a full restart (fresh login, fresh MQTT credentials) can recover from:
//   - MQTT auth failure (stale credentials rejected by Tuya broker)
//
// NOTE: account-conflict / token-rejection patterns (Tuya 1010 "multiple instances
// with same tuya account", "Re-auth failed after server token rejection") are
// intentionally NOT listed here. A restart cannot fix an account used by another
// instance — it only churns tokens and makes things worse. The plugins have their
// own auth circuit breakers and backoff (isAuthHealthy, "Will retry in 60s").
var restartOnLogPatterns = []string{
	"Connection refused: Not authorized",
}

var pluginStateNoiseKeys = map[string]struct{}{
	"manufacturer":     {},
	"model":            {},
	"name":             {},
	"serialnumber":     {},
	"serial_number":    {},
	"serial":           {},
	"firmware":         {},
	"firmwarerevision": {},
	"statusactive":     {},
}

func isAllowedPluginStateEntry(key string, value any) bool {
	if key == "" || value == nil {
		return false
	}
	// Internal keys prefixed with _ are plugin-private and must not
	// leak into the registry, SQLite, or WebSocket broadcasts.
	// Allow _capture_id — it is metadata consumed by registry.UpdateState
	// (extracted, used for ImageKey on motion timeline entries, and
	// stripped before persisting to device state) — and _remove_state, which
	// names the state keys to drop so a plugin can clear a stale value it can
	// no longer read.
	if strings.HasPrefix(key, "_") && key != "_capture_id" && key != "_remove_state" {
		return false
	}
	normalized := strings.ToLower(strings.TrimSpace(key))
	_, isNoise := pluginStateNoiseKeys[normalized]
	return !isNoise
}

var pluginMetadataNoiseKeys = map[string]struct{}{
	"service_inventory": {},
	"identity_reason":   {},
	"identity_serial":   {},
	"identity_stable":   {},
}

// pluginMetadataAuthoritativeKeys are metadata keys plugins own outright: when
// a re-registration no longer sends one, it must be dropped instead of being
// carried over from the previous registration. Otherwise a plugin that removes
// a control, stops declaring an activity key or changes its icon leaves stale
// metadata forever, because nothing else ever rewrites those keys.
//
// `hidden` is deliberately NOT in this set: it is owned by the hub (weather /
// presence sub-devices) and by the user through the app's Hide action, and a
// plugin re-registering must never clear it.
var pluginMetadataAuthoritativeKeys = map[string]struct{}{
	"ui":                    {},
	"notification_cooldown": {},
	"activity":              {},
	"icon":                  {},
	"virtual":               {},
	"kind":                  {},
	"subtitle":              {},
	"network":               {},
}

// IsPluginOwnedMetadataKey reports whether a key belongs to plugins. Client
// PATCHes must not be able to overwrite these — only the plugin that owns the
// device can.
func IsPluginOwnedMetadataKey(key string) bool {
	_, ok := pluginMetadataAuthoritativeKeys[key]
	return ok
}

// IsMetadataNoiseKey reports whether a key is internal plugin bookkeeping that
// must never be written by a client PATCH.
func IsMetadataNoiseKey(key string) bool {
	_, ok := pluginMetadataNoiseKeys[key]
	return ok
}

func filterPluginMetadata(meta map[string]any) map[string]any {
	if len(meta) == 0 {
		return meta
	}
	for k := range meta {
		if _, ok := pluginMetadataNoiseKeys[k]; ok {
			delete(meta, k)
		}
	}
	return meta
}

func filterPluginState(state map[string]any) map[string]any {
	if len(state) == 0 {
		return state
	}
	filtered := make(map[string]any, len(state))
	for k, v := range state {
		if isAllowedPluginStateEntry(k, v) {
			filtered[k] = v
		}
	}
	return filtered
}

// canonicalizeState returns a deterministic JSON representation of a state
// map suitable for equality comparison. encoding/json marshals map keys in
// sorted order, so two maps with the same key/value pairs (regardless of
// the order they were inserted or received) produce identical output.
// Returns "" if the map is nil/empty or cannot be marshalled.
func canonicalizeState(state map[string]any) string {
	if len(state) == 0 {
		return ""
	}
	b, err := json.Marshal(state)
	if err != nil {
		return ""
	}
	return string(b)
}

// forgetDeviceState drops the no-op diff cache for a device. Call this when
// the device is removed so a future re-registration with the same state
// keys isn't mistakenly treated as a duplicate of the deleted device.
func (m *Manager) forgetDeviceState(deviceID string) {
	m.lastInboundStateMu.Lock()
	delete(m.lastInboundState, deviceID)
	m.lastInboundStateMu.Unlock()
	// Same reasoning for buffered pre-registration updates: they are keyed by
	// deviceID and only drained by OnDevice, so a removed device would otherwise
	// keep its snapshots for the life of the process.
	m.mu.Lock()
	delete(m.pendingUpdates, deviceID)
	m.mu.Unlock()
}

// rememberDeviceState records the state the hub now holds for a device.
//
// The no-op dedup in handleDeviceUpdate exists to drop a poller re-sending the
// same values, and it compares against the last state seen *from the plugin*.
// Registration writes the device state through a different path that does not
// touch that cache, so without this a plugin restart leaves the cache holding
// the PRE-restart state entry: the device is re-registered with a changed value
// (say online:false) but the cache still says {"online":true}, and the first
// update that would put it back to true is silently dropped as a duplicate —
// leaving the stored value stuck at the registration value. Re-baselining the
// cache on registration keeps the comparison against what is actually stored.
func (m *Manager) rememberDeviceState(deviceID string, state map[string]any) {
	if deviceID == "" {
		return
	}
	m.lastInboundStateMu.Lock()
	m.lastInboundState[deviceID] = canonicalizeState(state)
	m.lastInboundStateMu.Unlock()
}

// handleDeviceUpdate is the Sandbox OnDeviceUpdate callback entry point.
// Extracted from the inline closure so it can be unit-tested without booting
// a plugin sandbox. It filters the state, drops no-op re-sends from timer-based
// pollers, buffers updates for unknown devices, and broadcasts to the hub.
func (m *Manager) handleDeviceUpdate(p *Plugin, deviceID string, state map[string]any) {
	state = filterPluginState(state)
	if len(state) == 0 {
		return
	}
	m.noteSessionDevice(p.ID, deviceID)
	canonical := canonicalizeState(state)
	m.lastInboundStateMu.Lock()
	prev, seen := m.lastInboundState[deviceID]
	m.lastInboundStateMu.Unlock()
	if seen && prev == canonical {
		m.log.Debug("device update from plugin — no-op, skipped",
			"plugin_id", p.ID,
			"device_id", deviceID,
		)
		return
	}
	target, err := m.reg.GetByID(deviceID)
	if err != nil {
		m.mu.Lock()
		// Bound the buffer. This map is only drained when the device eventually
		// registers (OnDevice), and nothing removes an entry for a device that
		// never does — a plugin reporting a changing state for an unknown id
		// (a deleted device, a bad id) would otherwise append a full state
		// snapshot per message into the Go heap for the life of the process.
		// The newest entries are the ones that matter, so drop from the front.
		if len(m.pendingUpdates[deviceID]) >= maxPendingUpdatesPerDevice {
			m.pendingUpdates[deviceID] = m.pendingUpdates[deviceID][1:]
		}
		m.pendingUpdates[deviceID] = append(m.pendingUpdates[deviceID], state)
		m.mu.Unlock()
		m.lastInboundStateMu.Lock()
		m.lastInboundState[deviceID] = canonical
		m.lastInboundStateMu.Unlock()
		m.log.Debug("buffered device update for unregistered device",
			"plugin_id", p.ID,
			"device_id", deviceID,
			"state", state,
		)
		return
	}
	// Foreign-state writes require devices:write (legacy = unrestricted).
	// This path never actuates — orchestrators that move hardware use
	// api.setDeviceValue (handleDeviceCommand).
	if target.PluginID != p.ID && !grants(permission.Keys(p.Permissions), "devices:write") {
		m.log.Warn("device update to foreign device denied",
			"plugin_id", p.ID,
			"device_id", deviceID,
			"owner_plugin_id", target.PluginID,
		)
		return
	}
	m.log.Debug("device update from plugin",
		"plugin_id", p.ID,
		"device_id", deviceID,
		"state", state,
	)
	updated, err := m.reg.UpdateState(deviceID, state)
	if err != nil {
		m.log.Debug("device update from plugin — device not found", "id", deviceID)
		return
	}
	m.lastInboundStateMu.Lock()
	m.lastInboundState[deviceID] = canonical
	m.lastInboundStateMu.Unlock()
	m.hub.Broadcast("device_updated", updated.SyncJSON())
	m.broadcastDeviceEvent(updated, p.ID, state)
}

// sweepStaleHostDirs removes plugin host temp dirs left behind by a previous hub
// process. Each host gets a unique /tmp/doimus-* directory holding its runner and
// binary payloads; a hub that is killed (crash, container stop, dev reload)
// cannot clean up after itself, so the next start does.
func sweepStaleHostDirs(log *slog.Logger) {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	matches, err := filepath.Glob(filepath.Join(os.TempDir(), "doimus-host-*"))
	if err != nil {
		return
	}
	for _, dir := range matches {
		// Never remove a host dir belonging to a live process: another hub
		// (or a parallel test binary) may be running plugins from it. Only
		// dirs whose owning pid is gone are stale residue.
		if pid, ok := hostDirPID(filepath.Base(dir)); ok && processAlive(pid) {
			continue
		}
		if err := os.RemoveAll(dir); err != nil {
			log.Warn("failed to remove stale plugin host dir", "dir", dir, "error", err)
		}
	}
}

// hostDirPID extracts the owning hub pid from a doimus-host-<pid>-<nanos>
// directory name.
func hostDirPID(name string) (int, bool) {
	rest, ok := strings.CutPrefix(name, "doimus-host-")
	if !ok {
		return 0, false
	}
	pidStr, _, ok := strings.Cut(rest, "-")
	if !ok {
		return 0, false
	}
	pid, err := strconv.Atoi(pidStr)
	if err != nil || pid <= 0 {
		return 0, false
	}
	return pid, true
}

// processAlive reports whether pid currently exists.
func processAlive(pid int) bool {
	if pid == os.Getpid() {
		return true
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// NewManager creates a Manager and reloads persisted plugins from the store.
func NewManager(
	store *registry.Store,
	reg *registry.Registry,
	hub automation.EventBroadcaster,
	nodePath string,
	installDir string,
	dataDir string,
	nodeHeapMB int,
	nodeSemiSpaceMB int,
	nodeOptimizeForSize bool,
	log *slog.Logger,
) (*Manager, error) {
	sweepStaleHostDirs(log)
	m := &Manager{
		plugins:             make(map[string]*Plugin),
		sandboxes:           make(map[string]*Sandbox),
		store:               store,
		reg:                 reg,
		hub:                 hub,
		nodePath:            nodePath,
		installDir:          installDir,
		dataDir:             dataDir,
		nodeHeapMB:          nodeHeapMB,
		nodeSemiSpaceMB:     nodeSemiSpaceMB,
		nodeOptimizeForSize: nodeOptimizeForSize,
		log:                 log,
		pendingUpdates:      make(map[string][]map[string]any),
		lastErrorRestart:    make(map[string]time.Time),
		FrameStore:          NewMJPEGStore(),
		ImageStore:          NewImageStore(dataDir),
		lastInboundState:    make(map[string]string),
		sessionDevices:      make(map[string]bool),
		logWriter:           newPluginLogWriter(store, log),
	}

	rows, err := store.GetAllPluginRows()
	if err != nil {
		return nil, fmt.Errorf("load plugins: %w", err)
	}
	for _, row := range rows {
		var cfg map[string]any
		_ = json.Unmarshal([]byte(row.Config), &cfg)
		if cfg == nil {
			cfg = map[string]any{}
		}
		// Permissions are persisted as keys and resolved to objects for the API.
		// KeysFromJSON tolerates the null this column held before it was
		// normalised, which is why older rows cannot re-emit `permissions: null`.
		permissions := permission.Resolve(permission.KeysFromJSON(row.Permissions))
		p := &Plugin{
			ID:           row.ID,
			PackageName:  row.PackageName,
			Repository:   row.Repository,
			DisplayName:  row.DisplayName,
			Version:      row.Version,
			Source:       row.Source,
			Status:       "stopped",
			Enabled:      row.Enabled,
			Config:       cfg,
			Permissions:  permissions,
			RestartCount: row.RestartCount,
			ErrorMessage: row.ErrorMessage,
			WarningCode:  row.WarningCode,
			WarningMsg:   row.WarningMessage,
		}
		p.schemaPath = m.schemaFile(p.PackageName)
		m.plugins[p.ID] = p
	}

	return m, nil
}

// RegisterLocalPlugins scans a directory for locally-developed plugin repos
// (each a subdirectory with a package.json declaring a doimus block), symlinks
// each one into the install dir, and registers it so the sandbox runs directly
// from the local source tree. DEV ONLY — callers must gate this behind a
// non-production environment check.
//
// Security notes:
//   - Only immediate children of root are considered; os.ReadDir never returns
//     entries containing "/" or "..", so the symlink name cannot escape installDir.
//   - Only directories whose package.json carries a doimus block are registered,
//     so arbitrary files/dirs are never linked.
//   - The symlink target is only created when it does not already exist, and a
//     package already registered is skipped.
func (m *Manager) RegisterLocalPlugins(root string) (int, error) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return 0, fmt.Errorf("resolve local plugins dir: %w", err)
	}
	// Remember where the repos live: a plugin started later syncs its
	// container-owned directory against this path.
	m.localPluginsRoot = absRoot
	entries, err := os.ReadDir(absRoot)
	if err != nil {
		return 0, fmt.Errorf("read local plugins dir %q: %w", absRoot, err)
	}

	registered := 0
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		dirName := entry.Name()

		// Skip if already registered.
		m.mu.RLock()
		duplicate := false
		for _, p := range m.plugins {
			if p.PackageName == dirName {
				duplicate = true
				break
			}
		}
		m.mu.RUnlock()
		if duplicate {
			continue
		}

		repoDir := filepath.Join(absRoot, dirName)
		manifest, mErr := readLocalPluginManifest(repoDir)
		if mErr != nil {
			m.log.Debug("skipping non-plugin local directory",
				"dir", dirName,
				"error", mErr,
			)
			continue
		}
		// The package name is the directory name, which os.ReadDir guarantees
		// is a single path component (no "/", no ".."). The name declared in
		// package.json (e.g. "@doimus/ring") is intentionally ignored — scoped
		// names fail validatePackageName and are not used here.
		if err := validatePackageName(dirName); err != nil {
			m.log.Warn("skipping local plugin with invalid directory name",
				"dir", dirName,
				"error", err,
			)
			continue
		}

		linkPath := filepath.Join(m.installDir, dirName)
		if _, err := os.Lstat(linkPath); err == nil {
			m.log.Warn("local plugin target already exists in install dir",
				"name", dirName,
				"path", linkPath,
			)
			continue
		}

		if _, err := m.linkLocalPlugin(repoDir, linkPath); err != nil {
			m.log.Warn("failed to link local plugin",
				"name", dirName,
				"error", err,
			)
			continue
		}

		// The dependencies are the container's own, not the host's: a plugin
		// that resolves them against the host's node_modules dies whenever
		// the host reinstalls or recreates its repo.
		if out, err := m.installNodeDeps(linkPath, false); err != nil {
			m.log.Warn("npm install for local plugin failed (non-fatal)",
				"name", dirName,
				"output", out,
				"error", err,
			)
		}

		if err := m.registerLocalPlugin(manifest, linkPath, dirName); err != nil {
			m.log.Warn("failed to register local plugin",
				"name", dirName,
				"error", err,
			)
			_ = os.Remove(linkPath)
			continue
		}

		m.log.Info("registered local plugin",
			"name", dirName,
			"symlink", linkPath,
		)
		registered++
	}
	return registered, nil
}

// readLocalPluginManifest reads and validates a plugin's package.json.
// It only returns success when the directory is a Doimus plugin (has a doimus block).
func readLocalPluginManifest(dir string) (*localPluginManifest, error) {
	data, err := os.ReadFile(filepath.Join(dir, "package.json"))
	if err != nil {
		return nil, fmt.Errorf("read package.json: %w", err)
	}
	var m localPluginManifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("parse package.json: %w", err)
	}
	if m.Doimus == nil {
		return nil, fmt.Errorf("not a doimus plugin (no doimus block)")
	}
	return &m, nil
}

// localPluginManifest is the subset of package.json needed for local registration.
// The package name is NOT read here — local plugins are registered under their
// directory name, so scoped package.json names (e.g. "@doimus/ring") work.
type localPluginManifest struct {
	Version string          `json:"version"`
	Doimus  json.RawMessage `json:"doimus"`
}

// ─── Local plugins (dev) ────────────────────────────────────────────
//
// A locally developed repo is wired into the container as a plugin directory
// the CONTAINER owns: the source is symlinked to the host, so an edit is
// live, but the dependency tree is installed here.
//
// The distinction is load-bearing. Node resolves a plugin's `require` from the
// REAL path of the file that asks, so a plugin loaded through a symlink to
// the host's repo resolved its dependencies against the HOST's node_modules.
// An npm install — or a repo recreate — on the host then took the running
// plugin down with it: measured on a live hub, the camera plugin crash-looped
// for three hours with "Cannot find module 'mqtt'" while its host repo had no
// node_modules, and the camera channel was down the whole time.
//
// The sandbox runs plugins with --preserve-symlinks, so the resolution chain
// stays inside the container's directory and finds the tree installed here.

// localDevPlugin reports whether a plugin runs from a locally developed repo.
//
// The row's source is not enough on its own: a plugin installed from git can
// still have its directory shadowed by a local repo, and then the row and the
// directory disagree. The directory is what the plugin actually runs, so it
// is what decides — whether it is the whole repo linked into place or the
// container's own directory with the source linked into it.
func (m *Manager) localDevPlugin(p *Plugin) bool {
	if p.Source == "local" {
		return true
	}
	if m.localPluginsRoot == "" {
		return false
	}
	linkPath := filepath.Join(m.installDir, p.PackageName)
	// The whole repo linked into place — the layout before the container owned
	// its dependency tree.
	if fi, err := os.Lstat(linkPath); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		target, err := os.Readlink(linkPath)
		if err == nil && strings.HasPrefix(target, m.localPluginsRoot) {
			return true
		}
	}
	// The container's own directory, with the source linked into it.
	entries, err := os.ReadDir(linkPath)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if e.Type()&os.ModeSymlink == 0 {
			continue
		}
		target, err := os.Readlink(filepath.Join(linkPath, e.Name()))
		if err != nil {
			continue
		}
		if strings.HasPrefix(target, m.localPluginsRoot) {
			return true
		}
	}
	return false
}

// markPluginLocal records that a plugin runs from a local repo.
//
// A plugin installed from git can have its directory shadowed by a local one,
// and then the row and the directory disagree. Left as a git install, the app
// offers an update that fetches and resets the HOST's checkout.
func (m *Manager) markPluginLocal(p *Plugin) {
	if p.Source == "local" {
		return
	}
	row, err := m.store.GetPluginRow(p.ID)
	if err != nil || row == nil {
		m.log.Warn("failed to read plugin row to mark it local",
			"name", p.PackageName,
			"error", err,
		)
		return
	}
	row.Source = "local"
	row.Repository = "local"
	if err := m.store.SavePluginRow(*row); err != nil {
		m.log.Warn("failed to mark plugin as local", "name", p.PackageName, "error", err)
		return
	}
	m.mu.Lock()
	p.Source = "local"
	p.Repository = "local"
	m.mu.Unlock()
	m.log.Info("plugin runs from a local repo, recorded as a local plugin",
		"name", p.PackageName,
	)
}

// linkLocalPlugin wires a locally developed repo into the container as a
// plugin directory the container owns. It reports whether the manifest moved.
func (m *Manager) linkLocalPlugin(repoDir, linkPath string) (bool, error) {
	// An earlier run may have left the whole repo symlinked here. That link
	// points into the host, so it has to go: the tree under it is the host's.
	if fi, err := os.Lstat(linkPath); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		if err := os.Remove(linkPath); err != nil {
			return false, fmt.Errorf("remove stale local plugin link: %w", err)
		}
	}
	if err := os.MkdirAll(linkPath, 0o755); err != nil {
		return false, fmt.Errorf("create local plugin dir: %w", err)
	}
	entries, err := os.ReadDir(repoDir)
	if err != nil {
		return false, fmt.Errorf("read local plugin dir: %w", err)
	}
	manifestMoved := false
	for _, e := range entries {
		name := e.Name()
		// The dependency tree is the container's, and the git metadata is the
		// host's: neither belongs in the plugin directory.
		if name == "node_modules" || name == ".git" {
			continue
		}
		src := filepath.Join(repoDir, name)
		dst := filepath.Join(linkPath, name)
		// The manifest and its lockfile are copied, not linked: npm writes the
		// lockfile next to the manifest, and the host's tree is read-only.
		if name == "package.json" || name == "package-lock.json" {
			moved, err := copyFileIfChanged(src, dst)
			if err != nil {
				return false, fmt.Errorf("copy %s: %w", name, err)
			}
			if moved && name == "package.json" {
				manifestMoved = true
			}
			continue
		}
		// RemoveAll on a symlink removes the link, not what it points at.
		if err := os.RemoveAll(dst); err != nil {
			return false, fmt.Errorf("clear %s: %w", name, err)
		}
		if err := os.Symlink(src, dst); err != nil {
			return false, fmt.Errorf("link %s: %w", name, err)
		}
	}
	return manifestMoved, nil
}

// syncLocalPlugin brings a local plugin's container-owned directory back in
// step with the host's repo: the source links are refreshed, the manifests
// are re-copied, and the dependencies are installed when they have to be.
func (m *Manager) syncLocalPlugin(pkgName string) {
	if m.localPluginsRoot == "" {
		return
	}
	repoDir := filepath.Join(m.localPluginsRoot, pkgName)
	linkPath := filepath.Join(m.installDir, pkgName)
	if _, err := os.Stat(repoDir); err != nil {
		return
	}
	manifestMoved, err := m.linkLocalPlugin(repoDir, linkPath)
	if err != nil {
		m.log.Warn("failed to sync local plugin", "name", pkgName, "error", err)
		return
	}
	// The tree is missing when the plugin directory was still a link to the
	// host's repo: that link carried the host's node_modules, not one.
	_, treeErr := os.Stat(filepath.Join(linkPath, "node_modules"))
	if !manifestMoved && treeErr == nil {
		return
	}
	m.log.Info("installing local plugin dependencies", "name", pkgName)
	if out, err := m.installNodeDeps(linkPath, false); err != nil {
		m.log.Warn("npm install for local plugin failed (non-fatal)",
			"name", pkgName,
			"output", out,
			"error", err,
		)
	}
}

// copyFileIfChanged copies src to dst, leaving dst alone when the bytes
// already match — so an unchanged manifest does not read as a change. It
// reports whether it wrote anything.
func copyFileIfChanged(src, dst string) (bool, error) {
	data, err := os.ReadFile(src)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	if existing, err := os.ReadFile(dst); err == nil && bytes.Equal(existing, data) {
		return false, nil
	}
	if err := os.WriteFile(dst, data, 0o644); err != nil {
		return false, err
	}
	return true, nil
}

// installNodeDeps installs a plugin's JS dependencies into its own directory.
// A plugin that ships a lockfile gets the pinned versions (npm ci); a local
// plugin is the exception, because the host's manifest is what is being
// developed and a lockfile that has not caught up with it must not block
// the install.
func (m *Manager) installNodeDeps(pluginDir string, pinned bool) ([]byte, error) {
	if m.installDeps != nil {
		return m.installDeps(pluginDir, pinned)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "npm", "install", "--ignore-scripts", "--prefix", pluginDir)
	if pinned {
		if _, err := os.Stat(filepath.Join(pluginDir, "package-lock.json")); err == nil {
			cmd = exec.CommandContext(ctx, "npm", "ci", "--ignore-scripts", "--prefix", pluginDir)
		}
	}
	return cmd.CombinedOutput()
}

// registerLocalPlugin persists a local plugin row and adds it to the in-memory map.
// The package name is the directory name (dirName), not the package.json name.
func (m *Manager) registerLocalPlugin(manifest *localPluginManifest, linkPath, dirName string) error {
	id := crypto.RandomID()

	// Read the declared permissions so a locally-registered plugin reports the
	// same capabilities as one installed from git. An invalid declaration is not
	// fatal here — dev plugins should still register — but it is surfaced.
	permissions, err := m.readPluginPermissions(dirName)
	if err != nil {
		m.log.Warn("local plugin declares invalid permissions; registering without them",
			"name", dirName,
			"error", err,
		)
		permissions = []permission.Permission{}
	}
	permJSON, _ := json.Marshal(permission.Keys(permissions))

	row := registry.PluginRow{
		ID:          id,
		PackageName: dirName,
		DisplayName: dirName,
		Version:     manifest.Version,
		Source:      "local",
		Status:      "stopped",
		Enabled:     true,
		Config:      "{}",
		Permissions: string(permJSON),
		CreatedAt:   time.Now(),
	}
	if err := m.store.SavePluginRow(row); err != nil {
		return fmt.Errorf("save plugin: %w", err)
	}

	p := &Plugin{
		ID:          id,
		PackageName: dirName,
		Repository:  "local",
		DisplayName: dirName,
		Version:     manifest.Version,
		Source:      "local",
		Status:      "stopped",
		Enabled:     true,
		Config:      map[string]any{},
		Permissions: permissions,
	}
	p.schemaPath = m.schemaFile(dirName)
	m.mu.Lock()
	m.plugins[id] = p
	m.mu.Unlock()
	return nil
}

// StopAll gracefully stops all running plugin sandboxes.
func (m *Manager) StopAll() {
	m.mu.Lock()
	m.stopping = true
	sandboxes := make([]*Sandbox, 0, len(m.sandboxes))
	for _, sb := range m.sandboxes {
		sandboxes = append(sandboxes, sb)
	}
	m.mu.Unlock()

	for _, sb := range sandboxes {
		sb.Stop()
	}

	m.mu.Lock()
	m.sandboxes = make(map[string]*Sandbox)
	m.mu.Unlock()
}

// RestartRunning starts all enabled plugins that are not already running.
func (m *Manager) RestartRunning() {
	// A new session starts here: forget which devices the previous process
	// saw, so the stale sweep judges re-registration against this run only.
	m.sessionDevicesMu.Lock()
	m.sessionDevices = make(map[string]bool)
	m.sessionPlugins = make(map[string]bool)
	m.sessionDevicesMu.Unlock()

	m.mu.RLock()
	var toStart []*Plugin
	var missing []*Plugin
	var disabled []*Plugin
	for _, p := range m.plugins {
		if !p.Enabled {
			m.log.Info("skipping disabled plugin on boot", "id", p.ID, "package", p.PackageName)
			disabled = append(disabled, p)
			continue
		}
		if _, hasSandbox := m.sandboxes[p.ID]; hasSandbox {
			continue
		}
		if !m.packageDirExists(p.PackageName) {
			missing = append(missing, p)
			continue
		}
		toStart = append(toStart, p)
	}
	m.mu.RUnlock()

	// A disabled plugin never starts, so it never gets the chance to clear a
	// warning persisted by an earlier run — the sandbox's isolation verdict
	// would otherwise stay on the row forever, describing a run that is not
	// happening. Clear it here so the row reflects the plugin's real state.
	for _, p := range disabled {
		m.setWarning(p.ID, "", "")
	}

	// Reconcile: an enabled plugin whose files are gone can never start, so it
	// would fail on every boot. Drop it instead of erroring forever.
	if len(missing) > 0 {
		// Guard the sweep on the install dir being readable. If it is missing or
		// unreadable (e.g. a volume that failed to mount), every plugin would
		// look absent and be wrongly removed.
		if _, err := os.ReadDir(m.installDir); err != nil {
			m.log.Warn("skipping plugin reconciliation: install dir unreadable",
				"dir", m.installDir, "error", err)
		} else {
			for _, p := range missing {
				m.log.Warn("removing plugin with missing install directory",
					"id", p.ID,
					"package", p.PackageName,
				)
				if err := m.Remove(p.ID); err != nil {
					m.log.Error("failed to remove plugin with missing install directory",
						"id", p.ID, "error", err)
				}
			}
		}
	}

	// Sweep install-dir directories no plugin row owns. A restore carries the
	// source hub's whole plugins directory, and an older removal could leave a
	// directory behind; an orphan is never run and only bloats the directory
	// (and every backup).
	m.pruneOrphanPluginDirs()

	for _, p := range toStart {
		if err := m.startPlugin(p); err != nil {
			m.log.Error("failed to restart plugin", "id", p.ID, "error", err)
		}
	}

	// Clean up orphaned devices, stale devices, and metadata noise keys in a single pass.
	m.cleanupDevices(time.Time{})
	// Clean up stale devices that were not re-registered during this restart.
	//
	// The sweep waits long enough for every plugin to finish registering: a
	// Tapo camera is only discovered on the LAN ~16s after the plugin starts,
	// and a sweep at 15s deleted it a second before it re-registered. Devices
	// are judged by whether their plugin mentioned them in this session, not
	// by a wall-clock age, and the age threshold is kept only as a grace
	// window so a device that is still being updated is never removed.
	time.AfterFunc(staleSweepDelay, func() {
		m.cleanupDevices(time.Now().Add(-staleSweepGrace))
	})
}

// pruneOrphanPluginDirs removes install-dir entries that no registered plugin
// owns. Only directories that look like a Doimus plugin (a package.json with a
// doimus block) are swept, so a misconfigured install dir cannot take unrelated
// directories with it.
func (m *Manager) pruneOrphanPluginDirs() {
	entries, err := os.ReadDir(m.installDir)
	if err != nil {
		// Guard on the install dir being readable: a volume that failed to mount
		// must not read as "every directory is an orphan".
		m.log.Warn("skipping orphan plugin sweep: install dir unreadable",
			"dir", m.installDir, "error", err)
		return
	}
	m.mu.RLock()
	known := make(map[string]bool, len(m.plugins))
	for _, p := range m.plugins {
		known[p.PackageName] = true
	}
	m.mu.RUnlock()

	for _, entry := range entries {
		name := entry.Name()
		if known[name] || strings.HasPrefix(name, ".") {
			continue
		}
		dir := filepath.Join(m.installDir, name)
		if info, err := os.Stat(dir); err != nil || !info.IsDir() {
			continue
		}
		if _, err := readLocalPluginManifest(dir); err != nil {
			continue
		}
		if err := os.RemoveAll(dir); err != nil {
			m.log.Warn("failed to remove orphan plugin directory", "dir", dir, "error", err)
			continue
		}
		m.log.Warn("removed orphan plugin directory not registered in the database", "dir", dir)
	}
}

// staleSweepDelay is how long after boot the stale-device sweep runs. It has
// to outlast the slowest plugin's registration phase.
const staleSweepDelay = 60 * time.Second

// staleSweepGrace is how long a device must have been untouched before the
// sweep may consider removing it. A device the owning plugin still reports is
// in the session set and never reaches this check.
const staleSweepGrace = 5 * time.Minute

// noteSessionDevice records that a plugin mentioned a device in this session,
// so the stale sweep leaves it alone, and that the plugin itself is alive in
// this session, so the sweep may judge the devices it did NOT mention.
func (m *Manager) noteSessionDevice(pluginID, deviceID string) {
	m.sessionDevicesMu.Lock()
	// A Manager is also built as a struct literal (tests), where the maps
	// would otherwise be nil.
	if m.sessionDevices == nil {
		m.sessionDevices = make(map[string]bool)
	}
	if m.sessionPlugins == nil {
		m.sessionPlugins = make(map[string]bool)
	}
	if deviceID != "" {
		m.sessionDevices[deviceID] = true
	}
	if pluginID != "" {
		m.sessionPlugins[pluginID] = true
	}
	m.sessionDevicesMu.Unlock()
}

// seenInSession reports whether a plugin mentioned this device in this session.
func (m *Manager) seenInSession(deviceID string) bool {
	m.sessionDevicesMu.Lock()
	seen := m.sessionDevices[deviceID]
	m.sessionDevicesMu.Unlock()
	return seen
}

// pluginSeenInSession reports whether the plugin has mentioned at least one
// device since the session (or a plugin update) started. A plugin that has not
// is still discovering: judging its devices as "dropped" would delete every
// row, its history and its automations because the plugin was slow, broken or
// disabled — not because the devices are gone.
func (m *Manager) pluginSeenInSession(pluginID string) bool {
	m.sessionDevicesMu.Lock()
	seen := m.sessionPlugins[pluginID]
	m.sessionDevicesMu.Unlock()
	return seen
}

// rememberRemovedRoom keeps a stale-deleted device's room for a late
// registration by the same plugin. Room belongs to the user, not the plugin,
// so a discovery that finishes after the sweep must not erase it.
func (m *Manager) rememberRemovedRoom(d *registry.Device) {
	if d == nil || d.Room == "" {
		return
	}
	m.removedRoomsMu.Lock()
	defer m.removedRoomsMu.Unlock()
	if m.removedRooms == nil {
		m.removedRooms = make(map[string]removedDeviceRoom)
	}
	m.removedRooms[d.ID] = removedDeviceRoom{
		PluginID:  d.PluginID,
		Room:      d.Room,
		RemovedAt: time.Now(),
	}
}

// restoreRemovedRoom returns the room remembered for a stale-deleted device
// when the same plugin re-registers that id within the memory window. Past the
// window the room memory in the database still has the assignment, so a long
// outage is not a permanent loss.
func (m *Manager) restoreRemovedRoom(d *registry.Device, pluginID string) {
	if d == nil || d.Room != "" {
		return
	}
	m.removedRoomsMu.Lock()
	entry, ok := m.removedRooms[d.ID]
	delete(m.removedRooms, d.ID)
	m.removedRoomsMu.Unlock()
	if ok && entry.PluginID == pluginID && time.Since(entry.RemovedAt) <= staleRoomMemory {
		m.log.Info("restoring room after stale deletion and re-registration",
			"device_id", d.ID,
			"room", entry.Room,
		)
		d.Room = entry.Room
		return
	}
	// Fall back to the persisted memory: same owner, any amount of time later.
	room, owner, err := m.store.RecalledDeviceRoom(d.ID)
	if err != nil || room == "" {
		return
	}
	if owner != "" && owner != pluginID {
		// A different *installed* plugin must not inherit another plugin's
		// room while that owner still exists. But a reinstall mints a fresh
		// plugin id for the same package: with the old owner gone, the room
		// belongs to the user and the device id, so the replacement restores it.
		m.mu.RLock()
		_, ownerInstalled := m.plugins[owner]
		m.mu.RUnlock()
		if ownerInstalled {
			return
		}
	}
	m.log.Info("restoring room from device room memory",
		"device_id", d.ID,
		"room", room,
	)
	d.Room = room
}

// cleanupDevices performs a single pass over all devices to:
// 1. Remove orphaned devices (owning plugin is no longer installed)
// 2. Clean noise keys from metadata
// 3. Remove stale devices (plugin registered this session but dropped the device) when threshold is non-zero
func (m *Manager) cleanupDevices(threshold time.Time) {
	allDevices := m.reg.GetAll()

	// A device's owner is the installed plugin record, not whether its sandbox
	// happens to be running: a disabled, stopped or erroring plugin still owns
	// its devices, and deleting them here would cascade away their timeline,
	// samples, energy history and automations just because the plugin is not
	// up. Only an uninstalled plugin (row gone) orphans its devices.
	m.mu.RLock()
	installedPluginIDs := make(map[string]bool, len(m.plugins))
	for pluginID := range m.plugins {
		installedPluginIDs[pluginID] = true
	}
	m.mu.RUnlock()

	var orphanedCount, cleanedCount, staleCount int
	for _, device := range allDevices {
		// Clean metadata noise keys for all devices.
		if len(device.Metadata) > 0 {
			before := len(device.Metadata)
			filterPluginMetadata(device.Metadata)
			if len(device.Metadata) != before {
				if err := m.reg.Save(device); err != nil {
					m.log.Warn("failed to save device after metadata cleanup", "id", device.ID, "error", err)
				}
				cleanedCount++
			}
		}

		if device.PluginID == "" {
			continue
		}

		if !installedPluginIDs[device.PluginID] {
			// Orphaned device - its plugin is gone.
			if err := m.reg.Delete(device.ID); err != nil {
				m.log.Warn("failed to delete orphaned device", "id", device.ID, "error", err)
				continue
			}
			m.forgetDeviceState(device.ID)
			orphanedCount++
			m.hub.Broadcast("device_removed", fiber.Map{"id": device.ID})
			continue
		}

		// Stale device check (only when threshold is set).
		//
		// A device is stale when its owning plugin mentioned other devices in
		// this session but not this one — that is the plugin dropping it. A
		// plugin that has mentioned nothing at all is still discovering (or is
		// disabled / failing to start): judging it would delete every device it
		// owns. The age threshold is only a grace window: a device still
		// receiving updates is not dropped, even if the plugin has not
		// re-registered it yet.
		if !threshold.IsZero() && device.UpdatedAt.Before(threshold) &&
			!m.seenInSession(device.ID) && m.pluginSeenInSession(device.PluginID) {
			if m.deleteStaleDevice(device, "removing stale device not re-registered on restart") {
				staleCount++
			}
		}
	}
	if orphanedCount > 0 {
		m.log.Info("cleaned up orphaned devices", "count", orphanedCount)
	}
	if cleanedCount > 0 {
		m.log.Info("cleaned device metadata noise keys", "count", cleanedCount)
	}
	if staleCount > 0 {
		m.log.Info("cleaned up stale devices", "count", staleCount)
	}
}

// GetAll returns all plugins with up-to-date device counts.
// Len returns the number of installed plugins (no deep copy).
func (m *Manager) Len() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.plugins)
}

func (m *Manager) GetAll() []*Plugin {
	m.mu.RLock()
	defer m.mu.RUnlock()
	counts := m.deviceCountMap()
	out := make([]*Plugin, 0, len(m.plugins))
	for _, p := range m.plugins {
		cp := *p
		cp.DeviceCount = counts[p.ID]
		cp.Actions = m.manifestActions(p.PackageName)
		out = append(out, &cp)
	}
	return out
}

// HostMemorySample is one Node process's latest memory reading together with the
// plugin it runs. One process serves one plugin, so a reading is attributed to
// that plugin.
type HostMemorySample struct {
	PluginID     string
	Package      string
	RSS          uint64
	HeapUsed     uint64
	HeapTotal    uint64
	External     uint64
	ArrayBuffers uint64
	SampledAt    time.Time
}

// HostMemorySamples returns the latest memory reading for every running plugin.
// Plugins whose process has not reported a sample yet are omitted.
func (m *Manager) HostMemorySamples() []HostMemorySample {
	m.mu.RLock()
	sandboxes := make([]*Sandbox, 0, len(m.sandboxes))
	for _, sb := range m.sandboxes {
		sandboxes = append(sandboxes, sb)
	}
	m.mu.RUnlock()

	out := make([]HostMemorySample, 0, len(sandboxes))
	for _, sb := range sandboxes {
		host := sb.hostRef()
		if host == nil {
			continue
		}
		rss, heapUsed, heapTotal, external, arrayBuffers, at := host.MemSample()
		if at.IsZero() {
			continue
		}
		out = append(out, HostMemorySample{
			PluginID:     sb.cfg.PluginID,
			Package:      sb.cfg.PackageName,
			RSS:          rss,
			HeapUsed:     heapUsed,
			HeapTotal:    heapTotal,
			External:     external,
			ArrayBuffers: arrayBuffers,
			SampledAt:    at,
		})
	}
	return out
}

// PluginMemory returns the memory reading of the process running pluginID.
func (m *Manager) PluginMemory(pluginID string) (HostMemorySample, bool) {
	for _, s := range m.HostMemorySamples() {
		if s.PluginID == pluginID {
			return s, true
		}
	}
	return HostMemorySample{}, false
}

// computeIntegrityHash computes a SHA-256 hash of the plugin's package.json
// and main entry file. Used to verify plugin integrity at startup (SEC-31).
func (m *Manager) computeIntegrityHash(packageName string) string {
	dir := packageName
	pkgPath := filepath.Join(m.installDir, dir, "package.json")
	h := sha256.New()

	data, err := os.ReadFile(pkgPath)
	if err != nil {
		return ""
	}
	h.Write(data)

	var pkg struct {
		Main string `json:"main"`
	}
	if json.Unmarshal(data, &pkg) == nil && pkg.Main != "" {
		entryPath := filepath.Join(m.installDir, dir, pkg.Main)
		if entryData, err := os.ReadFile(entryPath); err == nil {
			h.Write(entryData)
		}
	}

	return hex.EncodeToString(h.Sum(nil))
}

// readOAuthConfig reads the OAuth2 provider config from a plugin's package.json.
func (m *Manager) readOAuthConfig(packageName string) *registry.OAuthProvider {
	pkg, err := m.readPackageJSON(packageName)
	if err != nil || pkg.Doimus == nil {
		return nil
	}
	return pkg.Doimus.OAuth
}

// GetOAuthProvider reads the OAuth2 provider config from the plugin's package.json
// and merges the encrypted client_secret from the DB if available (SEC-29).
func (m *Manager) GetOAuthProvider(pluginID string) (*registry.OAuthProvider, error) {
	m.mu.RLock()
	p, ok := m.plugins[pluginID]
	m.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("plugin %q not found", pluginID)
	}
	pkg, err := m.readPackageJSON(p.PackageName)
	if err != nil {
		return nil, err
	}
	if pkg.Doimus == nil || pkg.Doimus.OAuth == nil {
		return nil, fmt.Errorf("plugin %q has no OAuth config in package.json", pluginID)
	}
	provider := pkg.Doimus.OAuth
	// SEC-29: prefer encrypted client_secret stored in DB over plaintext from package.json.
	storedSecret, err := m.store.GetOAuthClientSecret(pluginID)
	if err != nil {
		m.log.Warn("failed to read stored OAuth client secret", "plugin_id", pluginID, "error", err)
	}
	if storedSecret != "" {
		provider.ClientSecret = storedSecret
	}
	return provider, nil
}

// GetPluginSetup returns the plugin's declared setup flow, if it has one.
func (m *Manager) GetPluginSetup(pluginID string) (*PluginSetup, error) {
	m.mu.RLock()
	p, ok := m.plugins[pluginID]
	m.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("plugin %q not found", pluginID)
	}
	pkg, err := m.readPackageJSON(p.PackageName)
	if err != nil {
		return nil, err
	}
	if pkg.Doimus == nil || pkg.Doimus.Setup == nil {
		return nil, fmt.Errorf("plugin %q has no setup flow", pluginID)
	}
	setup := pkg.Doimus.Setup
	if setup.StartAction == "" || setup.StatusAction == "" {
		return nil, fmt.Errorf("plugin %q declares an incomplete setup flow", pluginID)
	}
	return setup, nil
}

// GetPluginManifestActions returns the actions a plugin declares in its
// manifest, so a caller can offer or validate them generically.
func (m *Manager) GetPluginManifestActions(pluginID string) ([]PluginAction, error) {
	m.mu.RLock()
	p, ok := m.plugins[pluginID]
	m.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("plugin %q not found", pluginID)
	}
	return m.manifestActions(p.PackageName), nil
}

// GetByID returns one plugin.
func (m *Manager) GetByID(id string) (*Plugin, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	p, ok := m.plugins[id]
	if !ok {
		return nil, fmt.Errorf("plugin %q not found", id)
	}
	cp := *p
	cp.DeviceCount = m.deviceCount(p.ID)
	return &cp, nil
}

// packageDirExists reports whether a plugin's package directory is present in
// the install dir, i.e. whether it can actually be started. A dangling symlink
// (a retired local plugin) counts as absent.
func (m *Manager) packageDirExists(packageName string) bool {
	_, err := os.Stat(filepath.Join(m.installDir, packageName))
	return err == nil
}

// readInstalledVersion reads the version from an installed plugin's package.json.
func (m *Manager) readInstalledVersion(packageName string) string {
	pkg, err := m.readPackageJSON(packageName)
	if err != nil {
		return ""
	}
	return pkg.Version
}

// GetConfigSchema returns config.schema.json for an installed plugin.
func (m *Manager) GetConfigSchema(id string) (json.RawMessage, error) {
	m.mu.RLock()
	p, ok := m.plugins[id]
	m.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("plugin %q not found", id)
	}
	if err := validatePackageName(p.PackageName); err != nil {
		return nil, err
	}

	dir := p.PackageName
	schemaPath := filepath.Join(m.installDir, dir, "config.schema.json")
	data, err := os.ReadFile(schemaPath)
	if err != nil {
		return nil, fmt.Errorf("read config schema: %w", err)
	}
	if !json.Valid(data) {
		return nil, fmt.Errorf("parse config schema: invalid json")
	}
	return json.RawMessage(data), nil
}

// Install clones a plugin repository, registers it, and starts the sandbox.
func (m *Manager) Install(packageName, repository string, cfg map[string]any) (*Plugin, error) {
	if err := validatePackageName(packageName); err != nil {
		return nil, err
	}
	if err := validateGitURL(repository); err != nil {
		return nil, err
	}

	m.log.Info("installing plugin",
		"package", packageName,
		"repository", repository,
		"config_entries", len(cfg),
	)

	// Check for duplicate package.
	m.mu.RLock()
	for _, existing := range m.plugins {
		if existing.PackageName == packageName {
			m.mu.RUnlock()
			return nil, fmt.Errorf("plugin already installed: %s", packageName)
		}
	}
	m.mu.RUnlock()

	id := crypto.RandomID()
	pluginDir := filepath.Join(m.installDir, packageName)
	p := &Plugin{
		ID:          id,
		PackageName: packageName,
		Repository:  repository,
		DisplayName: packageName,
		Status:      "installing",
		Enabled:     true,
		Config:      cfg,
		Source:      "git",
	}
	p.schemaPath = m.schemaFile(packageName)

	m.mu.Lock()
	m.plugins[id] = p
	m.mu.Unlock()

	m.hub.Broadcast("plugin_log", map[string]string{
		"plugin_id": id,
		"level":     "info",
		"line":      fmt.Sprintf("Cloning %s...", packageName),
	})

	// git clone
	m.log.Info("running git clone",
		"repository", repository,
		"plugin_id", id,
	)
	cloneCtx, cancelClone := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancelClone()
	cmd := exec.CommandContext(cloneCtx, "git", "clone", repository, pluginDir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		m.setStatus(id, "error", string(out))
		m.log.Error("git clone failed",
			"repository", repository,
			"plugin_id", id,
			"output", out,
			"error", err,
		)
		return nil, fmt.Errorf("git clone failed: %s", string(out))
	}
	m.log.Info("git clone finished",
		"package", packageName,
		"plugin_id", id,
		"output", out,
	)

	// Install JS dependencies via npm. Use npm ci when a lockfile exists
	// for reproducible installs (pinned dependency versions).
	m.log.Info("installing JS dependencies",
		"plugin_id", id,
	)
	npmOut, npmErr := m.installNodeDeps(pluginDir, true)
	if npmErr != nil {
		m.log.Warn("npm install for JS deps failed (non-fatal)",
			"plugin_id", id,
			"output", npmOut,
			"error", npmErr,
		)
	}

	m.hub.Broadcast("plugin_log", map[string]string{
		"plugin_id": id,
		"level":     "info",
		"line":      fmt.Sprintf("Installed %s successfully", packageName),
	})

	// Read installed version from package.json.
	installedVersion := m.readInstalledVersion(packageName)
	m.mu.Lock()
	p.Version = installedVersion
	m.mu.Unlock()
	m.forgetUpdateCheck(id)

	// SEC-29: Migrate OAuth client_secret from package.json to encrypted DB storage.
	if oa := m.readOAuthConfig(packageName); oa != nil && oa.ClientSecret != "" {
		if err := m.store.SaveOAuthClientSecret(id, oa.ClientSecret); err != nil {
			m.log.Warn("failed to migrate OAuth client_secret to DB",
				"plugin_id", id,
				"error", err,
			)
		}
	}

	// Read permissions from package.json. Reject install if the plugin
	// declares permissions outside the allowlist — fail fast so a
	// misconfigured or malicious plugin never reaches the sandbox.
	permissions, perr := m.readPluginPermissions(packageName)
	if perr != nil {
		m.setStatus(id, "error", perr.Error())
		m.log.Warn("plugin declares invalid permissions, rejecting install",
			"plugin_id", id,
			"error", perr,
		)
		return nil, fmt.Errorf("invalid plugin permissions: %w", perr)
	}
	m.mu.Lock()
	p.Permissions = permissions
	m.mu.Unlock()

	// Persist. Permissions are stored as bare keys so the column stays
	// comparable and the sandbox's key-based enforcement needs no translation.
	cfgJSON, _ := json.Marshal(cfg)
	permJSON, _ := json.Marshal(permission.Keys(permissions))
	integrityHash := m.computeIntegrityHash(packageName)
	row := registry.PluginRow{
		ID:            id,
		PackageName:   packageName,
		Repository:    repository,
		DisplayName:   packageName,
		Version:       installedVersion,
		Source:        "git",
		Status:        "stopped",
		Enabled:       true,
		Config:        string(cfgJSON),
		Permissions:   string(permJSON),
		IntegrityHash: integrityHash,
		CreatedAt:     time.Now(),
	}
	if err := m.store.SavePluginRow(row); err != nil {
		m.mu.Lock()
		delete(m.plugins, id)
		m.mu.Unlock()
		m.log.Error("failed to persist installed plugin",
			"package", packageName,
			"plugin_id", id,
			"error", err,
		)
		return nil, fmt.Errorf("save plugin: %w", err)
	}

	m.log.Info("starting installed plugin",
		"package", packageName,
		"plugin_id", id,
	)
	if err := m.startPlugin(p); err != nil {
		m.log.Error("start plugin after install failed", "error", err)
	}

	m.mu.RLock()
	result := *m.plugins[id]
	m.mu.RUnlock()
	result.DeviceCount = m.deviceCount(id)
	return &result, nil
}

// Update pulls the latest commit from a plugin's git repository and restarts
// the sandbox. It returns the updated Plugin on success. "Latest" means the
// remote default-branch HEAD: a push to that branch is the release, so there
// is no version argument to target.
func (m *Manager) Update(id string) (updated *Plugin, err error) {
	m.mu.RLock()
	p, ok := m.plugins[id]
	if !ok || p == nil {
		m.mu.RUnlock()
		return nil, fmt.Errorf("plugin %q not found", id)
	}
	packageName := p.PackageName
	repository := p.Repository
	currentVersion := p.Version
	m.mu.RUnlock()

	if err := validatePackageName(packageName); err != nil {
		return nil, err
	}

	m.updateMu.Lock()
	defer m.updateMu.Unlock()

	m.forgetUpdateCheck(id)

	m.log.Info("plugin update started",
		"plugin_id", id,
		"package", packageName,
		"current_version", currentVersion,
	)

	pluginDir := filepath.Join(m.installDir, packageName)

	m.log.Debug("updating plugin",
		"plugin_id", id,
		"plugin_dir", pluginDir,
	)

	// Tag the current commit so we can rollback if the update fails.
	currentHash, hashErr := m.currentCommitHash(pluginDir)
	if hashErr != nil {
		m.log.Warn("could not record current commit hash for rollback",
			"plugin_id", id,
			"error", hashErr,
		)
	}

	// Stop the running sandbox, if any.
	m.mu.Lock()
	if sb, hasSandbox := m.sandboxes[id]; hasSandbox {
		sb.Stop()
		delete(m.sandboxes, id)
	}
	m.mu.Unlock()

	m.setStatus(id, "installing", "")

	// Early-return paths must not leave the plugin stuck at "installing".
	defer func() {
		if err == nil {
			return
		}
		m.mu.RLock()
		cur := m.plugins[id]
		stuck := cur != nil && cur.Status == "installing"
		m.mu.RUnlock()
		if stuck {
			m.setStatus(id, "error", err.Error())
		}
	}()

	m.hub.Broadcast("plugin_log", map[string]string{
		"plugin_id": id,
		"level":     "info",
		"line":      fmt.Sprintf("Updating %s...", packageName),
	})

	// Fail early with a clear error when the plugin directory is missing.
	if _, statErr := os.Stat(pluginDir); statErr != nil {
		return nil, fmt.Errorf("plugin directory %q: %w", pluginDir, statErr)
	}

	// Probe remote connectivity with a short timeout so an unreachable remote
	// fails fast rather than after the 120s fetch timeout.
	lsCtx, lsCancel := context.WithTimeout(context.Background(), 10*time.Second)
	lsRemote := exec.CommandContext(lsCtx, "git", "-C", pluginDir, "ls-remote", "--heads", repository)
	lsOut, lsErr := lsRemote.CombinedOutput()
	lsCancel()
	if lsErr != nil {
		m.hub.Broadcast("plugin_log", map[string]string{
			"plugin_id": id,
			"level":     "error",
			"line":      fmt.Sprintf("Remote unreachable (ls-remote): %s", strings.TrimSpace(string(lsOut))),
		})
		m.setStatus(id, "error", fmt.Sprintf("remote unreachable: %s", lsErr))
		return nil, fmt.Errorf("remote unreachable: %w (output: %s)", lsErr, strings.TrimSpace(string(lsOut)))
	}

	// git fetch + hard reset (safe for auto-updates, handles local mods)
	m.hub.Broadcast("plugin_log", map[string]string{
		"plugin_id": id,
		"level":     "info",
		"line":      "Fetching latest version...",
	})

	gitCtx, gitCancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer gitCancel()

	// git fetch origin — fetches latest commits without merging
	fetchCmd := exec.CommandContext(gitCtx, "git", "-C", pluginDir, "fetch", "origin")
	fetchCmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	fetchOut, fetchErr := fetchCmd.CombinedOutput()

	m.broadcastLines(id, string(fetchOut))

	if fetchErr != nil {
		m.hub.Broadcast("plugin_log", map[string]string{
			"plugin_id": id,
			"level":     "error",
			"line":      fmt.Sprintf("Fetch failed: %s", fetchErr.Error()),
		})
		return m.failAndRestart(id, fmt.Errorf("git fetch failed: %w (output: %s)", fetchErr, strings.TrimSpace(string(fetchOut))))
	}

	// git reset --hard @{upstream} — fast-forwards to upstream, discarding local mods
	m.hub.Broadcast("plugin_log", map[string]string{
		"plugin_id": id,
		"level":     "info",
		"line":      "Applying update...",
	})

	resetCmd := exec.CommandContext(gitCtx, "git", "-C", pluginDir, "reset", "--hard", "@{upstream}")
	resetCmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	resetOut, resetErr := resetCmd.CombinedOutput()

	m.broadcastLines(id, string(resetOut))

	if resetErr != nil {
		m.hub.Broadcast("plugin_log", map[string]string{
			"plugin_id": id,
			"level":     "error",
			"line":      fmt.Sprintf("Reset failed: %s", resetErr.Error()),
		})
		return m.failAndRestart(id, fmt.Errorf("git reset failed: %w (output: %s)", resetErr, strings.TrimSpace(string(resetOut))))
	}

	// Re-install JS dependencies after updating. Use npm ci when a lockfile
	// exists for reproducible installs (pinned dependency versions).
	m.log.Info("reinstalling JS dependencies after update",
		"plugin_id", id,
	)
	npmOut, npmErr := m.installNodeDeps(pluginDir, true)
	if npmErr != nil {
		m.log.Warn("npm install after update failed (non-fatal)",
			"plugin_id", id,
			"output", npmOut,
			"error", npmErr,
		)
	} else {
		m.log.Info("npm install output",
			"plugin_id", id,
			"output", npmOut,
		)
	}

	// Read and persist the updated version.
	installedVersion := m.readInstalledVersion(packageName)
	m.mu.Lock()
	if p, ok := m.plugins[id]; ok {
		p.Version = installedVersion
	}
	m.mu.Unlock()

	// Refresh declared permissions from the updated manifest so a capability the
	// new version adds (e.g. notifications) is granted without a reinstall.
	if updatedPerms, perr := m.readPluginPermissions(packageName); perr == nil {
		permJSON, _ := json.Marshal(permission.Keys(updatedPerms))
		if err := m.store.SetPluginPermissions(id, string(permJSON)); err != nil {
			m.log.Warn("failed to persist plugin permissions after update",
				"plugin_id", id,
				"error", err,
			)
		} else {
			m.mu.Lock()
			if p, ok := m.plugins[id]; ok {
				p.Permissions = updatedPerms
			}
			m.mu.Unlock()
		}
	} else {
		m.log.Warn("plugin declares invalid permissions after update; keeping the stored set",
			"plugin_id", id,
			"error", perr,
		)
	}

	if err := m.store.SetPluginVersion(id, installedVersion); err != nil {
		m.log.Error("failed to persist plugin version after update",
			"plugin_id", id,
			"version", installedVersion,
			"error", err,
		)
	}

	// Clear the stored integrity hash — the update changed files on disk, so the
	// SEC-31 check in startPlugin would reject them. Clearing the hash tells
	// startPlugin to skip the check; we explicitly acknowledge this is a controlled update.
	if err := m.store.SetPluginIntegrityHash(id, ""); err != nil {
		m.log.Error("failed to clear integrity hash after update",
			"plugin_id", id,
			"error", err,
		)
	}

	m.hub.Broadcast("plugin_log", map[string]string{
		"plugin_id": id,
		"level":     "info",
		"line":      fmt.Sprintf("Updated %s to version %s", packageName, installedVersion),
	})

	m.mu.RLock()
	updatedPlugin, ok := m.plugins[id]
	wasEnabled := ok && updatedPlugin != nil && updatedPlugin.Enabled
	m.mu.RUnlock()
	if !ok || updatedPlugin == nil {
		return nil, fmt.Errorf("plugin %q was removed during update", id)
	}

	// Start the new version. Its devices are kept and updated in place by the
	// registration callback (OnDevice merges an existing same-plugin row), so
	// the update must not delete them: deleting a device cascades to its
	// timeline, samples, energy history and any automations referencing it.
	// Only devices the updated plugin no longer registers are removed, by a
	// stale sweep that runs once the registration window has passed.
	if wasEnabled {
		updateStartedAt := time.Now()
		m.forgetPluginSessionDevices(id)
		if err := m.startPlugin(updatedPlugin); err != nil {
			m.log.Error("start plugin after update failed, rolling back",
				"plugin_id", id,
				"error", err,
			)
			// Rollback to the previous commit.
			if currentHash != "" {
				if rbErr := m.rollbackToCommit(pluginDir, currentHash); rbErr != nil {
					m.log.Error("rollback failed",
						"plugin_id", id,
						"error", rbErr,
					)
				}
			}
			return m.failAndRestart(id, fmt.Errorf("start after update failed: %w", err))
		}
		m.scheduleUpdateSweep(id, updateStartedAt, 1)
	} else {
		m.setStatus(id, "stopped", "")
	}

	m.mu.RLock()
	resultPtr, ok := m.plugins[id]
	m.mu.RUnlock()
	if !ok || resultPtr == nil {
		return nil, fmt.Errorf("plugin %q was removed during update", id)
	}
	result := *resultPtr
	result.DeviceCount = m.deviceCount(id)
	return &result, nil
}

// failAndRestart restarts the old plugin version after an update failure.
func (m *Manager) failAndRestart(id string, err error) (*Plugin, error) {
	m.mu.RLock()
	recoverP := m.plugins[id]
	m.mu.RUnlock()
	if recoverP != nil {
		if startErr := m.startPlugin(recoverP); startErr != nil {
			m.log.Error("failed to restart old plugin version after update failure",
				"plugin_id", id,
				"error", startErr,
			)
			m.setStatus(id, "error", err.Error())
		}
	} else {
		m.setStatus(id, "error", err.Error())
	}
	return nil, err
}

// broadcastLines broadcasts each non-empty line as a plugin_log WS event.
func (m *Manager) broadcastLines(id, output string) {
	for _, line := range strings.Split(output, "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			m.hub.Broadcast("plugin_log", map[string]string{
				"plugin_id": id,
				"level":     "info",
				"line":      trimmed,
			})
		}
	}
}

// currentCommitHash returns the current HEAD commit hash for a git directory.
func (m *Manager) currentCommitHash(pluginDir string) (string, error) {
	cmd := exec.Command("git", "-C", pluginDir, "rev-parse", "HEAD")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git rev-parse: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}

// rollbackToCommit resets a plugin directory to a specific commit.
func (m *Manager) rollbackToCommit(pluginDir, commitHash string) error {
	cmd := exec.Command("git", "-C", pluginDir, "reset", "--hard", commitHash)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("git reset --hard %s: %w (output: %s)", commitHash, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// forgetPluginSessionDevices clears the session mention marks for a plugin's
// current devices. Called before starting an updated plugin version so the
// post-update sweep can tell which devices the new version re-registered from
// the ones it dropped.
func (m *Manager) forgetPluginSessionDevices(pluginID string) {
	devices := m.reg.GetAll()
	m.sessionDevicesMu.Lock()
	for _, d := range devices {
		if d.PluginID == pluginID {
			delete(m.sessionDevices, d.ID)
		}
	}
	delete(m.sessionPlugins, pluginID)
	m.sessionDevicesMu.Unlock()
}

// staleSweepMaxAttempts bounds how many registration windows the post-update
// sweep waits for a plugin that has not mentioned a single device yet.
const staleSweepMaxAttempts = 5

// scheduleUpdateSweep waits one registration window before judging an updated
// (or reconfigured) plugin's devices. A plugin that has not mentioned a single
// device by then is still discovering — not dropping its devices — so the
// sweep waits again instead of deleting rows it may be about to re-register.
func (m *Manager) scheduleUpdateSweep(pluginID string, updateStartedAt time.Time, attempt int) {
	time.AfterFunc(staleSweepDelay, func() {
		m.mu.RLock()
		_, active := m.sandboxes[pluginID]
		m.mu.RUnlock()
		if !active {
			return
		}
		if !m.pluginSeenInSession(pluginID) {
			if attempt >= staleSweepMaxAttempts {
				m.log.Info("stale sweep skipped: plugin registered no device after restart",
					"plugin_id", pluginID)
				return
			}
			m.scheduleUpdateSweep(pluginID, updateStartedAt, attempt+1)
			return
		}
		m.sweepPluginStaleDevices(pluginID, updateStartedAt)
	})
}

// sweepPluginStaleDevices removes devices of one plugin that the updated
// version never re-registered or updated after the update started. Their
// rows (and thus their timeline, samples, energy history and automations) are
// deleted only here, after the registration window — devices the plugin still
// owns keep their row untouched.
func (m *Manager) sweepPluginStaleDevices(pluginID string, updateStartedAt time.Time) {
	m.mu.RLock()
	_, active := m.sandboxes[pluginID]
	m.mu.RUnlock()
	if !active {
		return
	}
	// A plugin that has mentioned no device at all has not finished
	// registering (or failed to start): its silence is not "dropped every
	// device", and deleting them would cascade away their history.
	if !m.pluginSeenInSession(pluginID) {
		m.log.Info("stale sweep deferred: plugin has not registered a device yet",
			"plugin_id", pluginID)
		return
	}
	removed := 0
	for _, device := range m.reg.GetAll() {
		if device.PluginID != pluginID {
			continue
		}
		if !device.UpdatedAt.Before(updateStartedAt) || m.seenInSession(device.ID) {
			continue
		}
		if m.deleteStaleDevice(device, "removing stale device not re-registered after plugin update") {
			removed++
		}
	}
	if removed > 0 {
		m.log.Info("cleaned up stale devices after plugin update",
			"plugin_id", pluginID,
			"count", removed,
		)
	}
}

// deleteStaleDevice removes a device its owning plugin no longer reports,
// keeping its room assignment for a late re-registration. Returns whether the
// row was deleted.
func (m *Manager) deleteStaleDevice(device *registry.Device, reason string) bool {
	m.log.Warn(reason,
		"device_id", device.ID,
		"device_name", device.Name,
		"plugin_id", device.PluginID,
		"updated_at", device.UpdatedAt,
	)
	if err := m.reg.Delete(device.ID); err != nil {
		m.log.Warn("failed to delete stale device", "id", device.ID, "error", err)
		return false
	}
	m.rememberRemovedRoom(device)
	m.forgetDeviceState(device.ID)
	m.hub.Broadcast("device_removed", fiber.Map{"id": device.ID})
	return true
}

// runtimeConfig returns a copy of a plugin's config with the hub's identity
// and coordinates injected. This is runtime-only: the values are never stored
// with the plugin's own config.
func (m *Manager) runtimeConfig(cfg map[string]any) map[string]any {
	hubID, hubErr := m.store.GetOrCreateHubID()
	if hubErr != nil {
		m.log.Warn("failed to resolve hub id", "error", hubErr)
	}
	// Plugins that need the position (e.g. adaptive lighting for sun altitude)
	// read hub_latitude / hub_longitude from getConfig() instead of asking the
	// user again.
	hubLat, hubLon, hubLocOK := m.store.GetHubCoordinates()
	if !hubLocOK {
		m.log.Debug("no hub coordinates configured; plugins needing position will report unconfigured")
	}
	runtimeCfg := cfg
	if hubID != "" || hubLocOK {
		if runtimeCfg == nil {
			runtimeCfg = make(map[string]any)
		}
		runtimeCfg = maps.Clone(runtimeCfg)
		if hubID != "" {
			runtimeCfg["hub_id"] = hubID
		}
		if hubLocOK {
			runtimeCfg["hub_latitude"] = hubLat
			runtimeCfg["hub_longitude"] = hubLon
		}
	}
	return runtimeCfg
}

// UpdateConfig persists a new config for a plugin. If the plugin is running,
// its sandbox is restarted so plugins that do not implement live config reload
// still pick up the new settings.
func (m *Manager) UpdateConfig(id string, cfg map[string]any) (*Plugin, error) {
	m.mu.Lock()
	p, ok := m.plugins[id]
	if !ok {
		m.mu.Unlock()
		return nil, fmt.Errorf("plugin %q not found", id)
	}
	if err := validatePackageName(p.PackageName); err != nil {
		m.mu.Unlock()
		return nil, err
	}
	p.Config = cfg
	m.mu.Unlock()

	// Persist the updated config.
	cfgJSON, _ := json.Marshal(cfg)
	row, err := m.store.GetPluginRow(id)
	if err != nil {
		return nil, fmt.Errorf("get plugin row: %w", err)
	}
	row.Config = string(cfgJSON)
	if err := m.store.SavePluginRow(*row); err != nil {
		return nil, fmt.Errorf("save plugin config: %w", err)
	}

	// If the plugin is running, try live config push first (avoids restart).
	m.mu.RLock()
	sb, hasSandbox := m.sandboxes[id]
	m.mu.RUnlock()
	if hasSandbox {
		cfgJSON, _ := json.Marshal(m.runtimeConfig(cfg))
		if err := sb.SetConfig(string(cfgJSON)); err == nil {
			m.log.Info("config pushed live to plugin", "plugin_id", id)
			// Replay the device graph right behind the config on the same FIFO
			// stream. A plugin that restarts its runtime in setConfig() would
			// otherwise still have an empty device mirror when the config test
			// action arrives — the app fires it immediately after the save.
			if sb.IsEventSubscribed() {
				if err := sb.SendDeviceSnapshot(m.deviceSnapshotJSON()); err != nil {
					m.log.Warn("device_snapshot not delivered after live config push",
						"plugin_id", id, "error", err)
				}
			}
		} else {
			// Live push failed (channel full or sandbox busy) — restart.
			m.log.Info("live config push unavailable, restarting plugin",
				"plugin_id", id,
				"error", err,
			)
			sb.Stop()
			m.mu.Lock()
			delete(m.sandboxes, id)
			m.mu.Unlock()

			// A config change restarts the plugin, but its devices are not the
			// plugin's to lose: re-registration merges the existing rows, and
			// the post-restart sweep removes only devices the new config no
			// longer registers. Deleting them here would cascade away their
			// timeline, samples, energy history and automations.
			restartStartedAt := time.Now()
			m.forgetPluginSessionDevices(id)
			if err := m.startPlugin(p); err != nil {
				return nil, fmt.Errorf("restart plugin after config update: %w", err)
			}
			m.scheduleUpdateSweep(id, restartStartedAt, 1)
		}
	}

	m.mu.RLock()
	result := *m.plugins[id]
	m.mu.RUnlock()
	result.DeviceCount = m.deviceCount(id)
	return &result, nil
}

// Remove stops and deletes a plugin.
func (m *Manager) Remove(id string) error {
	m.mu.Lock()
	p := m.plugins[id]
	sb, hasSandbox := m.sandboxes[id]
	if hasSandbox {
		sb.Stop()
		delete(m.sandboxes, id)
	}
	delete(m.plugins, id)
	m.mu.Unlock()

	if err := m.store.DeletePlugin(id); err != nil {
		return err
	}
	// The plugin is gone, so its persisted log lines are orphaned residue.
	if err := m.store.DeletePluginLogs(id); err != nil {
		m.log.Warn("failed to delete plugin logs", "plugin_id", id, "error", err)
	}

	// Devices belong to an installed plugin: once the plugin is gone there is
	// nobody left to register them, so they are removed here explicitly (the
	// boot orphan sweep is only a safety net for rows whose plugin was never
	// registered). The room memory outlives the delete, so a reinstall that
	// restores the same device ids gets the user's rooms back.
	for _, d := range m.reg.GetAll() {
		if d.PluginID != id {
			continue
		}
		m.rememberRemovedRoom(d)
		if err := m.reg.Delete(d.ID); err != nil {
			m.log.Warn("failed to delete plugin device",
				"plugin_id", id, "device_id", d.ID, "error", err)
			continue
		}
		m.forgetDeviceState(d.ID)
		m.hub.Broadcast("device_removed", fiber.Map{"id": d.ID})
	}

	// Remove the plugin directory and its state directory to reclaim disk space.
	if p != nil {
		pluginDir := filepath.Join(m.installDir, p.PackageName)
		if err := os.RemoveAll(pluginDir); err != nil {
			m.log.Warn("failed to remove plugin directory",
				"plugin_id", id,
				"dir", pluginDir,
				"error", err,
			)
		}
		if dataDir := pluginDataDir(m.dataDir, p.PackageName); dataDir != "" {
			if err := os.RemoveAll(dataDir); err != nil {
				m.log.Warn("failed to remove plugin data directory",
					"plugin_id", id,
					"dir", dataDir,
					"error", err,
				)
			}
		}
	}
	return nil
}

// Restart stops a plugin's sandbox (if running) and starts it again.
func (m *Manager) Restart(id string) (*Plugin, error) {
	m.mu.Lock()
	p, ok := m.plugins[id]
	if !ok {
		m.mu.Unlock()
		return nil, fmt.Errorf("plugin %q not found", id)
	}
	if sb, hasSandbox := m.sandboxes[id]; hasSandbox {
		sb.Stop()
		delete(m.sandboxes, id)
	}
	m.mu.Unlock()

	if err := m.startPlugin(p); err != nil {
		return p, err
	}

	m.mu.Lock()
	p.RestartCount = 0
	m.mu.Unlock()
	_ = m.store.SetPluginRestartCount(id, 0)

	m.setStatus(id, "running", "")
	m.hub.Broadcast("plugin_restarted", map[string]any{"plugin_id": id, "restart_count": 0})
	return p, nil
}

// SetEnabled enables or disables a plugin. Disabling stops the sandbox and
// marks the plugin so it is not started on hub boot; enabling starts it.
func (m *Manager) SetEnabled(id string, enabled bool) (*Plugin, error) {
	m.mu.Lock()
	p, ok := m.plugins[id]
	if !ok {
		m.mu.Unlock()
		return nil, fmt.Errorf("plugin %q not found", id)
	}
	if p.Enabled == enabled {
		m.mu.Unlock()
		return p, nil
	}
	p.Enabled = enabled
	m.mu.Unlock()

	if !enabled {
		// Stop the sandbox and remove it so the error-restart path can't restart it.
		m.mu.Lock()
		if sb, hasSandbox := m.sandboxes[id]; hasSandbox {
			sb.Stop()
			delete(m.sandboxes, id)
		}
		m.mu.Unlock()
		m.setStatus(id, "stopped", "")
		// A stopped plugin cannot clear its own warning, so the row would keep
		// a verdict from a run that no longer exists.
		m.setWarning(id, "", "")
		if err := m.store.SetPluginEnabled(id, false); err != nil {
			m.log.Error("failed to persist plugin disabled", "plugin_id", id, "error", err)
		}
		m.hub.Broadcast("plugin_disabled", map[string]any{"plugin_id": id})
		return p, nil
	}

	// Enabled — start the sandbox if not already running.
	m.mu.RLock()
	_, hasSandbox := m.sandboxes[id]
	m.mu.RUnlock()
	if !hasSandbox {
		if err := m.startPlugin(p); err != nil {
			m.log.Error("start plugin after enable failed", "plugin_id", id, "error", err)
			return p, err
		}
	}
	m.setStatus(id, "running", "")
	if err := m.store.SetPluginEnabled(id, true); err != nil {
		m.log.Error("failed to persist plugin enabled", "plugin_id", id, "error", err)
	}
	m.hub.Broadcast("plugin_enabled", map[string]any{"plugin_id": id})
	return p, nil
}

// getOAuthTokens retrieves stored OAuth tokens for a plugin, if available.
func (m *Manager) getOAuthTokens(pluginID string) *OAuthTokenData {
	tokens, err := m.store.GetOAuthTokens(pluginID)
	if err != nil {
		return nil
	}
	if tokens.AccessToken == "" {
		return nil
	}
	return &OAuthTokenData{
		AccessToken:  tokens.AccessToken,
		RefreshToken: tokens.RefreshToken,
		TokenType:    tokens.TokenType,
		ExpiresAt:    tokens.ExpiresAt,
	}
}

// HubDeviceEventSource identifies writes that originated in the hub itself
// (REST/app, automations, AI, MCP) rather than in a plugin echo. It is not a
// plugin ID and never equals a device owner's ID, so an orchestrator can tell
// a human/app change apart from both its own commands and the owner's report.
const HubDeviceEventSource = "hub"

// BroadcastHubDeviceState notifies subscribed orchestrators that the hub has
// already written state and forwarded it to the owning plugin. Callers have
// performed the registry update and SetValueToDevice forwarding; this only
// closes the notification gap that used to leave orchestrators waiting for the
// owner's echo (potentially a full poll cycle) before honouring a manual change.
func (m *Manager) BroadcastHubDeviceState(deviceID string, state map[string]any) {
	if m == nil || len(state) == 0 {
		return
	}
	dev, err := m.reg.GetByID(deviceID)
	if err != nil || dev == nil {
		return
	}
	m.broadcastDeviceEvent(dev, HubDeviceEventSource, state)
}

// broadcastDeviceEvent sends a device_event to all subscribed sandboxes. The
// device's display metadata (name, type, capabilities) rides along so plugins
// don't have to resolve the id against the registry themselves.
func (m *Manager) broadcastDeviceEvent(dev *registry.Device, sourcePluginID string, state map[string]any) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, sb := range m.sandboxes {
		if sb.IsEventSubscribed() {
			sb.SendDeviceEvent(dev, sourcePluginID, state)
		}
	}
}

// registrationAdoption decides whether incomingPluginID may take over the
// registration of an existing device owned by another plugin or the hub.
// Accepting such a claim re-points device.PluginID at the squatter, and
// SetValueToDevice routes every later command into it — so a hub-owned id is
// never adoptable, a running owner's id is refused, and only an id whose
// owner has no sandbox can be superseded (the retire-and-replace flow).
func (m *Manager) registrationAdoption(existing *registry.Device, incomingPluginID string) (bool, string) {
	if existing.PluginID == "" {
		return false, "the id belongs to a hub-owned device"
	}
	m.mu.RLock()
	_, ownerActive := m.sandboxes[existing.PluginID]
	m.mu.RUnlock()
	if ownerActive {
		return false, "the id is owned by another running plugin"
	}
	return true, ""
}

// takeCommandToken consumes one cross-plugin command from pluginID's budget,
// returning false when the plugin is commanding faster than the refill rate.
func (m *Manager) takeCommandToken(pluginID string) bool {
	m.commandBudgetMu.Lock()
	defer m.commandBudgetMu.Unlock()
	if m.commandBudget == nil {
		m.commandBudget = make(map[string]*commandTokens)
	}
	b := m.commandBudget[pluginID]
	if b == nil {
		b = &commandTokens{tokens: commandBurst, last: time.Now()}
		m.commandBudget[pluginID] = b
	}
	now := time.Now()
	b.tokens += now.Sub(b.last).Seconds() * commandRefillPerSec
	if b.tokens > commandBurst {
		b.tokens = commandBurst
	}
	b.last = now
	if b.tokens < 1 {
		if now.Sub(b.warnedAt) > time.Minute {
			b.warnedAt = now
			m.log.Warn("cross-plugin command rate-limited",
				"plugin_id", pluginID,
				"limit_per_min", int(commandRefillPerSec*60),
				"burst", int(commandBurst),
				"hint", "api.setDeviceValue calls exceeded the rate limit; sustained control loops should command each device about once per second",
			)
		}
		return false
	}
	b.tokens--
	return true
}

// handleDeviceCommand services api.setDeviceValue from a plugin: the sandbox
// has already checked devices:write. The write mirrors the automation
// engine's executeSetDevice order — registry first, then actuation — so the
// app sees the value immediately and the owning plugin moves the hardware.
func (m *Manager) handleDeviceCommand(sourcePluginID, deviceID, key string, value any) {
	if !isAllowedPluginStateEntry(key, value) {
		m.log.Warn("device_command dropped: invalid key",
			"source_plugin_id", sourcePluginID, "device_id", deviceID, "key", key)
		return
	}
	device, err := m.reg.GetByID(deviceID)
	if err != nil {
		m.log.Warn("device_command dropped: unknown device",
			"source_plugin_id", sourcePluginID, "device_id", deviceID)
		return
	}
	// Capabilities are the write allowlist on this path too: the REST API rejects
	// undeclared keys (api/devices.go setDeviceState), so a cross-plugin command
	// must not be the one way to inject arbitrary keys into a device's state.
	if !slices.Contains(device.Capabilities, key) {
		m.log.Warn("device_command dropped: key not declared in the target's capabilities",
			"source_plugin_id", sourcePluginID, "device_id", deviceID,
			"key", key, "capabilities", device.Capabilities)
		return
	}
	// A plugin commanding its own device needs no budget: that path existed
	// before orchestration and is bounded by the plugin's own logic. The
	// budget guards only foreign writes, where the caller cannot see the
	// cost its loop imposes on another plugin's hardware.
	foreign := device.PluginID != sourcePluginID
	if foreign {
		if !m.takeCommandToken(sourcePluginID) {
			return
		}
	}
	state := map[string]any{key: value}
	var updated *registry.Device
	if foreign {
		updated, err = m.reg.UpdateStateWithSource(deviceID, state, sourcePluginID)
	} else {
		updated, err = m.reg.UpdateState(deviceID, state)
	}
	if err != nil {
		m.log.Debug("device_command: device vanished mid-update", "device_id", deviceID)
		return
	}
	m.SetValueToDevice(deviceID, key, value)
	m.hub.Broadcast("device_updated", updated.SyncJSON())
	m.broadcastDeviceEvent(updated, sourcePluginID, state)
}

// deviceSnapshotJSON marshals the current device graph for the sandbox's
// device_snapshot reply, so an orchestrator's mirror is complete from its
// first tick instead of waiting for every device to change.
func (m *Manager) deviceSnapshotJSON() json.RawMessage {
	raw, _ := json.Marshal(m.reg.GetAllSyncJSON())
	return raw
}

// InstallDir returns the directory where plugins are installed.
func (m *Manager) InstallDir() string {
	return m.installDir
}

// Rollback rolls back a plugin to its previous git commit (before the last update).
func (m *Manager) Rollback(id string) (*Plugin, error) {
	m.mu.RLock()
	p, ok := m.plugins[id]
	if !ok || p == nil {
		m.mu.RUnlock()
		return nil, fmt.Errorf("plugin %q not found", id)
	}
	packageName := p.PackageName
	m.mu.RUnlock()

	m.forgetUpdateCheck(id)

	pluginDir := filepath.Join(m.installDir, packageName)

	// Get the parent of HEAD (the commit before the last update).
	cmd := exec.Command("git", "-C", pluginDir, "rev-parse", "HEAD~1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return p, fmt.Errorf("no previous commit to rollback to: %w", err)
	}
	previousHash := strings.TrimSpace(string(out))

	m.updateMu.Lock()
	defer m.updateMu.Unlock()

	// Stop the sandbox.
	m.mu.Lock()
	if sb, hasSandbox := m.sandboxes[id]; hasSandbox {
		sb.Stop()
		delete(m.sandboxes, id)
	}
	m.mu.Unlock()

	// Rollback to the previous commit.
	resetCmd := exec.Command("git", "-C", pluginDir, "reset", "--hard", previousHash)
	resetCmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	resetOut, resetErr := resetCmd.CombinedOutput()
	if resetErr != nil {
		return m.failAndRestart(id, fmt.Errorf("git rollback failed: %w (output: %s)", resetErr, strings.TrimSpace(string(resetOut))))
	}

	// Reinstall dependencies.
	npmOut, npmErr := m.installNodeDeps(pluginDir, true)
	if npmErr != nil {
		m.log.Warn("npm install after rollback failed (non-fatal)",
			"plugin_id", id,
			"output", npmOut,
			"error", npmErr,
		)
	}

	// Update version.
	installedVersion := m.readInstalledVersion(packageName)
	m.mu.Lock()
	if p, ok := m.plugins[id]; ok {
		p.Version = installedVersion
	}
	m.mu.Unlock()

	// Restart if it was enabled.
	m.mu.RLock()
	updatedPlugin, ok := m.plugins[id]
	wasEnabled := ok && updatedPlugin != nil && updatedPlugin.Enabled
	m.mu.RUnlock()
	if ok && updatedPlugin != nil && wasEnabled {
		if err := m.startPlugin(updatedPlugin); err != nil {
			m.log.Error("start plugin after rollback failed", "error", err)
			return updatedPlugin, err
		}
	}

	m.hub.Broadcast("plugin_updated", updatedPlugin)
	return updatedPlugin, nil
}

// Action runs a plugin-defined action (see Sandbox.SendAction). A plugin that
// declares no handler for the action never answers, and the call times out.
func (m *Manager) Action(pluginID, action string, params map[string]any) (json.RawMessage, error) {
	m.mu.RLock()
	sb, ok := m.sandboxes[pluginID]
	m.mu.RUnlock()
	if !ok || sb == nil {
		return nil, fmt.Errorf("plugin %q is not running", pluginID)
	}
	ctx, cancel := context.WithTimeout(context.Background(), actionTimeout+5*time.Second)
	defer cancel()
	return sb.SendAction(ctx, action, params)
}

// SetOAuthTokens pushes refreshed OAuth tokens to the plugin sandbox.
func (m *Manager) SetOAuthTokens(pluginID string, tokens *OAuthTokenData) {
	if tokens == nil {
		return
	}
	m.mu.RLock()
	sb, ok := m.sandboxes[pluginID]
	m.mu.RUnlock()
	if ok && sb != nil {
		_ = sb.SetOAuthTokens(tokens)
	}
}

// SetNotifier wires plugin-initiated push notifications (api.notify) to the hub
// notifier. Set once at startup, after the push service exists. Without it,
// plugin notifications are dropped.
func (m *Manager) SetNotifier(f func(pluginID, title, body string, data map[string]string)) {
	m.notifierMu.Lock()
	m.notifier = f
	m.notifierMu.Unlock()
}

// handlePluginNotification forwards a notification a plugin emitted via
// api.notify to the configured notifier, minting one-shot action tokens for any
// interactive buttons the plugin declared. Client-supplied action tokens are
// never trusted: any data["actions"] the plugin sent is stripped and replaced
// with the hub-minted buttons.
func (m *Manager) handlePluginNotification(pluginID, title, body string, data map[string]string, actions []NotificationAction) {
	clean := make(map[string]string, len(data)+1)
	for key, value := range data {
		if key == "actions" {
			continue
		}
		clean[key] = value
	}
	if encoded := m.mintNotificationActions(pluginID, actions); encoded != "" {
		clean["actions"] = encoded
	}

	m.notifierMu.RLock()
	notify := m.notifier
	m.notifierMu.RUnlock()
	if notify != nil {
		notify(pluginID, title, body, clean)
	}
}

// mintNotificationActions stores a pending plugin action per declared button
// and returns the client-facing JSON button list (title + opaque token). The
// plugin identity and action name stay server-side.
func (m *Manager) mintNotificationActions(pluginID string, actions []NotificationAction) string {
	if len(actions) > maxPluginNotificationActions {
		actions = actions[:maxPluginNotificationActions]
	}
	now := time.Now()
	buttons := make([]notificationActionButton, 0, len(actions))

	m.pushActionMu.Lock()
	if m.pendingPushActions == nil {
		m.pendingPushActions = make(map[string]pendingPluginPushAction)
	}
	for token, pending := range m.pendingPushActions {
		if now.After(pending.expiresAt) {
			delete(m.pendingPushActions, token)
		}
	}
	for _, action := range actions {
		title := strings.TrimSpace(action.Title)
		name := strings.TrimSpace(action.Action)
		if title == "" || name == "" {
			continue
		}
		ttl := defaultPluginPushActionTTL
		if action.TTLSeconds > 0 {
			ttl = time.Duration(action.TTLSeconds) * time.Second
			if ttl > maxPluginPushActionTTL {
				ttl = maxPluginPushActionTTL
			}
		}
		token := "act_" + crypto.RandomID()
		m.pendingPushActions[token] = pendingPluginPushAction{
			pluginID:  pluginID,
			action:    name,
			params:    maps.Clone(action.Params),
			expiresAt: now.Add(ttl),
		}
		buttons = append(buttons, notificationActionButton{Title: title, Token: token})
	}
	m.pushActionMu.Unlock()

	if len(buttons) == 0 {
		return ""
	}
	encoded, err := json.Marshal(buttons)
	if err != nil {
		return ""
	}
	return string(encoded)
}

// ConsumePushAction resolves and burns a plugin notification action token, then
// runs the plugin action it names through the sandbox action path. The token is
// deleted before execution so a double tap, app retry or concurrent request
// cannot run the action more than once.
func (m *Manager) ConsumePushAction(token string) error {
	m.pushActionMu.Lock()
	pending, ok := m.pendingPushActions[token]
	if ok {
		delete(m.pendingPushActions, token)
	}
	m.pushActionMu.Unlock()
	if !ok {
		return fmt.Errorf("unknown or already used action")
	}
	if time.Now().After(pending.expiresAt) {
		return fmt.Errorf("action expired")
	}
	if _, err := m.Action(pending.pluginID, pending.action, pending.params); err != nil {
		return err
	}
	return nil
}

// startPlugin launches the Node.js sandbox for a plugin.
func (m *Manager) startPlugin(p *Plugin) error {
	if p == nil {
		return fmt.Errorf("cannot start plugin: nil plugin")
	}

	cfgJSON, _ := json.Marshal(m.runtimeConfig(p.Config))

	// A local plugin's directory belongs to the container: refresh it against
	// the host's repo before the sandbox starts, so the dependency tree
	// matches the manifest the host is developing.
	if m.localDevPlugin(p) {
		m.syncLocalPlugin(p.PackageName)
		// The directory is the container's now and holds a local repo's
		// source: the row has to say so, or the app offers a git update that
		// would fetch and reset the HOST's checkout.
		m.markPluginLocal(p)
	}

	var sb *Sandbox
	// Installs clone into a directory named exactly after the package, so the
	// package name is the directory name.
	pkgDir := p.PackageName

	// SEC-31: Verify plugin integrity before starting the sandbox.
	currentHash := m.computeIntegrityHash(p.PackageName)
	row, rowErr := m.store.GetPluginRow(p.ID)
	if rowErr != nil {
		m.log.Warn("failed to read plugin row for integrity check",
			"plugin_id", p.ID,
			"error", rowErr,
		)
	} else if row == nil {
		m.log.Warn("plugin row missing for integrity check",
			"plugin_id", p.ID,
		)
	} else if row.IntegrityHash != "" && currentHash != "" && currentHash != row.IntegrityHash {
		m.log.Error("plugin integrity check failed — files may have been tampered with",
			"plugin_id", p.ID,
			"stored_hash", row.IntegrityHash,
			"current_hash", currentHash,
		)
		return fmt.Errorf("plugin %s integrity check failed: stored=%s current=%s", p.ID, row.IntegrityHash[:8], currentHash[:8])
	}

	// Reconcile the stored permissions with the installed manifest before the
	// sandbox reads them: a plugin updated under an older hub (before refresh-
	// on-update existed) or a local plugin whose manifest changed would
	// otherwise start with a stale capability set.
	m.refreshPluginPermissions(p)

	pluginData, dataErr := preparePluginDataDir(m.dataDir, pkgDir)
	if dataErr != nil {
		m.log.Warn("failed to prepare plugin data directory",
			"plugin_id", p.ID,
			"package", pkgDir,
			"error", dataErr,
		)
	}

	sb = NewSandbox(SandboxConfig{
		PluginID:            p.ID,
		PackageName:         pkgDir,
		Config:              string(cfgJSON),
		Permissions:         permission.Keys(p.Permissions),
		NodePath:            m.nodePath,
		InstallDir:          m.installDir,
		DataDir:             pluginData,
		NodeHeapMB:          m.nodeHeapMB,
		NodeSemiSpaceMB:     m.nodeSemiSpaceMB,
		NodeOptimizeForSize: m.nodeOptimizeForSize,
		Log:                 m.log,
		FrameStore:          m.FrameStore,
		ImageStore:          m.ImageStore,
		OnDevice: func(d *registry.Device) {
			d.PluginID = p.ID
			d.State = filterPluginState(d.State)
			d.Metadata = filterPluginMetadata(d.Metadata)
			m.noteSessionDevice(p.ID, d.ID)

			// Room belongs to the user and the device id, not to the plugin
			// process: restore it from memory before the row-level merge, so it
			// holds whether the row is fresh (re-created) or still exists with an
			// empty room (a path that saved room="" must not blank the memory).
			m.restoreRemovedRoom(d, p.ID)

			// Flush any buffered state updates that arrived before registration.
			m.mu.Lock()
			if buffered, ok := m.pendingUpdates[d.ID]; ok {
				m.log.Debug("flushing buffered device updates",
					"device_id", d.ID,
					"buffered_count", len(buffered),
				)
				for _, partial := range buffered {
					for k, v := range partial {
						if isAllowedPluginStateEntry(k, v) {
							d.State[k] = v
						}
					}
				}
				delete(m.pendingUpdates, d.ID)
			}
			m.mu.Unlock()

			existing, _ := m.reg.GetByID(d.ID)
			if existing != nil {
				// Device with this ID already exists
				if existing.PluginID == p.ID {
					mergePluginDeviceMetadata(existing, d)

					m.log.Debug("device_upsert: existing device from same plugin, updating",
						"device_id", d.ID,
						"device_name", d.Name,
						"plugin_id", p.ID,
						"existing_name", existing.Name,
						"existing_type", string(existing.Type),
						"new_type", string(d.Type),
					)
					if existing.Type != d.Type {
						m.log.Info("device type changed",
							"device_id", d.ID,
							"device_name", d.Name,
							"old_type", string(existing.Type),
							"new_type", string(d.Type),
						)
						m.hub.Broadcast("device_type_changed", fiber.Map{
							"id":       d.ID,
							"old_type": existing.Type,
							"new_type": d.Type,
						})
					}

					// Preserve battery_low from existing device state on re-registration.
					// Plugins often send a default battery_low value on init (e.g. false)
					// before the real value arrives via device_update. Keeping the
					// previously persisted value prevents spurious timeline entries.
					if oldBL, ok := existing.State["battery_low"]; ok {
						d.State["battery_low"] = oldBL
					}

					// Blinds register with a placeholder position of 0 (closed) when the
					// cloud read fails, because the account device list carries the DP
					// model rather than the reading. A plugin restart would otherwise
					// clobber the persisted position with 0, making every curtain look
					// closed on the next app load. Preserve the persisted value only
					// in that placeholder case (incoming position 0 while a non-zero
					// value is already stored); a freshly read non-zero position, or a
					// curtain that is genuinely closed (0 == 0), is taken as-is.
					if existing.Type == registry.TypeBlind {
						inPos, hasIn := d.State["position"]
						if hasIn {
							n, isNum := inPos.(float64)
							if isNum && n == 0 {
								if oldPos, ok2 := existing.State["position"]; ok2 {
									if on, onNum := oldPos.(float64); onNum && on != 0 {
										d.State["position"] = oldPos
									}
								}
							}
						}
						// control is a command echo, not a reading — never clobber
						// a stored one with an empty placeholder.
						if inCtrl, _ := d.State["control"].(string); inCtrl == "" {
							if oldCtrl, ok2 := existing.State["control"]; ok2 {
								d.State["control"] = oldCtrl
							}
						}
					}

					if err := m.reg.Save(d); err != nil {
						m.log.Error("save device from plugin", "error", err)
					}
					m.rememberDeviceState(d.ID, d.State)
					m.hub.Broadcast("device_updated", d.SyncJSON())
					return
				}
				// Refuse when the current owner can still service the id —
				// see registrationAdoption. Otherwise adopt, preserving the
				// user-managed fields, and fall through to the upsert.
				m.log.Warn("device_id collision: existing device from different plugin",
					"device_id", d.ID,
					"device_name", d.Name,
					"incoming_plugin_id", p.ID,
					"existing_plugin_id", existing.PluginID,
					"existing_name", existing.Name,
				)
				if adopt, why := m.registrationAdoption(existing, p.ID); !adopt {
					m.log.Warn("device_register refused: id not adoptable",
						"device_id", d.ID,
						"incoming_plugin_id", p.ID,
						"existing_plugin_id", existing.PluginID,
						"reason", why)
					sb.warn("device_register_refused", fmt.Sprintf(
						"Registration of %q was refused: %s.", d.ID, why))
					return
				}
				preserveUserFieldsOnCollision(existing, d)
				// Fall through — will overwrite in SQLite (ON CONFLICT upsert).
			} else {
				// The stale sweep may have deleted this device seconds before a
				// slow plugin discovered it. Restore the user's room assignment
				// instead of re-registering it as a fresh, unassigned row.
				m.restoreRemovedRoom(d, p.ID)
				// Debug: fires once per device per plugin registration, so a full
				// boot re-registers every device and dumps every state payload.
				m.log.Debug("device_register: new device",
					"device_id", d.ID,
					"device_name", d.Name,
					"device_type", string(d.Type),
					"plugin_id", p.ID,
					"capabilities", d.Capabilities,
					"state", d.State,
				)
			}

			// Warn if another device from the same plugin already has the same name
			// but a different ID. This suggests a naming collision that should be
			// disambiguated (e.g. using model or room in the UI).
			for _, other := range m.reg.GetAll() {
				if other.PluginID == p.ID && other.Name == d.Name && other.ID != d.ID {
					m.log.Warn("device name collision within plugin",
						"name", d.Name,
						"new_id", d.ID,
						"existing_id", other.ID,
					)
				}
			}

			// New device (or cross-plugin collision): save and increment count.
			if err := m.reg.Save(d); err != nil {
				m.log.Error("save device from plugin", "error", err)
				return
			}
			m.rememberDeviceState(d.ID, d.State)
			m.hub.Broadcast("device_added", d.SyncJSON())
		},
		OnDeviceUpdate: func(deviceID string, state map[string]any) {
			m.handleDeviceUpdate(p, deviceID, state)
		},
		OnLog: func(level, message string) {
			m.hub.Broadcast("plugin_log", map[string]string{
				"plugin_id": p.ID,
				"level":     level,
				"line":      message,
			})
			if m.logWriter != nil {
				m.logWriter.enqueue(p.ID, level, message)
			}
			for _, pattern := range restartOnLogPatterns {
				if !strings.Contains(message, pattern) {
					continue
				}
				m.mu.Lock()
				lastRestart, ok := m.lastErrorRestart[p.ID]
				now := time.Now()
				if ok && now.Sub(lastRestart) < 30*time.Second {
					m.mu.Unlock()
					m.log.Warn("plugin restart rate-limited",
						"plugin_id", p.ID,
						"reason", "repeated error pattern",
					)
					return
				}
				m.lastErrorRestart[p.ID] = now
				m.mu.Unlock()

				m.log.Error("error pattern detected, restarting plugin",
					"plugin_id", p.ID,
					"message", message,
				)

				sb.Stop()

				pluginID := p.ID
				time.AfterFunc(5*time.Second, func() {
					m.mu.Lock()
					current, stillExists := m.plugins[pluginID]
					if stillExists {
						delete(m.sandboxes, pluginID)
					}
					m.mu.Unlock()

					// Plugin may have been disabled while the restart was pending.
					if !stillExists || !current.Enabled {
						return
					}

					m.log.Info("restarting plugin after error pattern",
						"plugin_id", pluginID)
					m.setStatus(pluginID, "stopped", "")

					if err2 := m.startPlugin(current); err2 != nil {
						m.log.Error("plugin restart after error pattern failed",
							"plugin_id", pluginID, "error", err2)
						return
					}
					m.hub.Broadcast("plugin_restarted", map[string]any{
						"plugin_id":     pluginID,
						"restart_count": current.RestartCount,
					})
				})
				return
			}
		},
		OnWarning: func(pluginID, code, message string) {
			// An empty code is the sandbox reporting "isolation succeeded" — the
			// clear that overwrites a warning persisted by an earlier unsandboxed
			// run. It is not itself a warning, so it must not be logged as one.
			if code != "" {
				m.log.Info("plugin warning",
					"plugin_id", pluginID,
					"code", code,
					"message", message,
				)
			}
			m.setWarning(pluginID, code, message)
		},
		OnEventSubscribe: m.deviceSnapshotJSON,
		OnDeviceCommand:  m.handleDeviceCommand,
		OnNotification:   m.handlePluginNotification,
		OnCrash: func(err error) {
			m.handlePluginFailure(p.ID, err.Error(), "crashed")
		},
		OnWebrtcSignaling: func(pluginID, deviceID string, data json.RawMessage) {
			m.log.Debug("broadcasting webrtc_signaling",
				"plugin_id", pluginID,
				"device_id", deviceID,
				"data_len", len(data),
			)
			m.hub.Broadcast("webrtc_signaling", map[string]any{
				"plugin_id": pluginID,
				"device_id": deviceID,
				"data":      json.RawMessage(data),
			})
		},
		OnFrameStored: func(pluginID, deviceID string, live bool) {
			// A live frame only refreshes the live view; a stored image is a
			// captured event and means the timeline changed. Broadcasting the
			// same event for both made the app reload the timeline several times
			// a second while a camera streamed.
			event := "frame_updated"
			if live {
				event = "live_frame"
			}
			m.hub.Broadcast(event, map[string]string{
				"plugin_id": pluginID,
				"device_id": deviceID,
			})
		},
	})

	host := newHost(sb.cfg)
	if err := host.Start(); err != nil {
		m.setStatus(p.ID, "error", err.Error())
		return err
	}
	if err := host.Add(sb); err != nil {
		m.setStatus(p.ID, "error", err.Error())
		return err
	}
	// Wait for the runner to confirm the plugin loaded. A plugin whose start()
	// blocks never answers and is killed instead of being reported running.
	if err := sb.WaitStarted(pluginStartupTimeout); err != nil {
		sb.Stop()
		m.setStatus(p.ID, "error", err.Error())
		return err
	}

	// Record start time for uptime tracking.
	p.LastStarted = time.Now()

	// Inject OAuth tokens if available.
	if tokens := m.getOAuthTokens(p.ID); tokens != nil {
		if err := sb.SetOAuthTokens(tokens); err != nil {
			m.log.Warn("failed to inject OAuth tokens into sandbox",
				"plugin_id", p.ID, "error", err)
		}
	}

	m.mu.Lock()
	m.sandboxes[p.ID] = sb
	p.Status = "running"
	p.ErrorMessage = ""
	m.mu.Unlock()

	_ = m.store.SetPluginStatus(p.ID, "running", "")
	m.clearRestartLimitWarning(p.ID)
	return nil
}

func (m *Manager) setStatus(id, status, errMsg string) {
	m.mu.Lock()
	if p, ok := m.plugins[id]; ok {
		p.Status = status
		p.ErrorMessage = errMsg
	}
	m.mu.Unlock()
	_ = m.store.SetPluginStatus(id, status, errMsg)
}

// setWarning records a structured plugin warning (or clears it when code is
// empty) and broadcasts the change so clients can update live. Repeated
// reports of the same warning are no-ops.
func (m *Manager) setWarning(id, code, message string) {
	m.mu.Lock()
	p, ok := m.plugins[id]
	if ok {
		if p.WarningCode == code && p.WarningMsg == message {
			m.mu.Unlock()
			return
		}
		p.WarningCode = code
		p.WarningMsg = message
	}
	m.mu.Unlock()
	if !ok {
		return
	}
	_ = m.store.SetPluginWarning(id, code, message)
	m.hub.Broadcast("plugin_warning", map[string]string{
		"plugin_id": id,
		"code":      code,
		"message":   message,
	})
}

func (m *Manager) deviceCountMap() map[string]int {
	counts := make(map[string]int)
	for _, d := range m.reg.GetAll() {
		if d.PluginID != "" {
			counts[d.PluginID]++
		}
	}
	return counts
}

func (m *Manager) deviceCount(pluginID string) int {
	count := 0
	for _, d := range m.reg.GetAll() {
		if d.PluginID == pluginID {
			count++
		}
	}
	return count
}

// mergePluginDeviceMetadata preserves user-managed fields, existing state,
// and metadata when a plugin re-registers a device after restart.
func mergePluginDeviceMetadata(existing, incoming *registry.Device) {
	if existing == nil || incoming == nil {
		return
	}
	if existing.Name != "" {
		incoming.Name = existing.Name
	}
	if existing.Room != "" {
		incoming.Room = existing.Room
	}
	if !existing.CreatedAt.IsZero() {
		incoming.CreatedAt = existing.CreatedAt
	}
	// Preserve existing state keys that the incoming device doesn't provide.
	// Plugins often register devices with partial/null state (e.g. contact
	// sensor with ContactSensorState=null), then push the actual value later
	// via device_update. Without this merge, those keys are lost on restart.
	for k, v := range existing.State {
		if !isAllowedPluginStateEntry(k, v) {
			continue
		}
		if _, exists := incoming.State[k]; !exists {
			if incoming.State == nil {
				incoming.State = make(map[string]any)
			}
			incoming.State[k] = v
		}
	}
	// Merge metadata: plugin-provided values take precedence, but preserve
	// any metadata keys that the plugin no longer sends — except the
	// authoritative ones (e.g. `ui`), which must not outlive the plugin's own
	// declaration of them.
	if existing.Metadata != nil {
		if incoming.Metadata == nil {
			incoming.Metadata = make(map[string]any)
		}
		for k, v := range existing.Metadata {
			if _, authoritative := pluginMetadataAuthoritativeKeys[k]; authoritative {
				continue
			}
			if _, exists := incoming.Metadata[k]; !exists {
				incoming.Metadata[k] = v
			}
		}
	}
	if existing.Extra != nil {
		if incoming.Extra == nil {
			incoming.Extra = make(map[string]any)
		}
		for k, v := range existing.Extra {
			if _, exists := incoming.Extra[k]; !exists {
				incoming.Extra[k] = v
			}
		}
	}
}

// preserveUserFieldsOnCollision carries user-managed fields (room, name) from an
// existing device onto an incoming device that collides on ID but comes from a
// different plugin. Without it, the un-merged upsert in OnDevice would blank a
// room the user assigned from the app.
func preserveUserFieldsOnCollision(existing, incoming *registry.Device) {
	if existing == nil || incoming == nil {
		return
	}
	if incoming.Room == "" {
		incoming.Room = existing.Room
	}
	if incoming.Name == "" {
		incoming.Name = existing.Name
	}
}

// SetValueToDevice forwards a state change to the plugin sandbox that owns the
// given device. It is fire-and-forget — errors are logged but not returned,
// so the API response is never blocked on the plugin.
func (m *Manager) SetValueToDevice(deviceID, key string, value any) {
	device, err := m.reg.GetByID(deviceID)
	if err != nil {
		return
	}
	if device.PluginID == "" {
		return // virtual device, no plugin to notify
	}

	m.mu.RLock()
	sb, ok := m.sandboxes[device.PluginID]
	m.mu.RUnlock()

	if !ok {
		m.recordCommand(device.PluginID, true, "plugin sandbox not running")
		m.log.Error("command dropped: plugin sandbox not running",
			"plugin_id", device.PluginID,
			"device_id", deviceID,
			"key", key)
		return
	}

	// Forward synchronously (preserving command order), then log the plugin's
	// acknowledgement or failure asynchronously so the API stays responsive.
	resultCh := sb.SendCommand(deviceID, key, value, commandAckTimeout)
	go func() {
		err := <-resultCh
		if err != nil {
			m.recordCommand(device.PluginID, true, err.Error())
			m.log.Warn("plugin command failed",
				"plugin_id", device.PluginID,
				"device_id", deviceID,
				"key", key,
				"error", err)
			return
		}
		m.recordCommand(device.PluginID, false, "")
		m.log.Debug("plugin command acknowledged",
			"plugin_id", device.PluginID,
			"device_id", deviceID,
			"key", key)
	}()
}

// PluginCPU returns the last sampled CPU percent for a running plugin, and
// whether a sample is available.
func (m *Manager) PluginCPU(pluginID string) (float64, bool) {
	m.mu.RLock()
	sb := m.sandboxes[pluginID]
	m.mu.RUnlock()
	if sb == nil {
		return 0, false
	}
	host := sb.hostRef()
	if host == nil {
		return 0, false
	}
	return host.CPUPercent()
}

// CommandStats returns the plugin's command delivery counters: sent, failed,
// and the most recent failure message.
func (m *Manager) CommandStats(pluginID string) (sent, failed uint64, lastError string) {
	m.commandStatsMu.Lock()
	defer m.commandStatsMu.Unlock()
	st := m.commandStats[pluginID]
	if st == nil {
		return 0, 0, ""
	}
	return st.sent, st.failed, st.lastError
}

func (m *Manager) recordCommand(pluginID string, failed bool, errMsg string) {
	m.commandStatsMu.Lock()
	defer m.commandStatsMu.Unlock()
	if m.commandStats == nil {
		m.commandStats = make(map[string]*commandStat)
	}
	st := m.commandStats[pluginID]
	if st == nil {
		st = &commandStat{}
		m.commandStats[pluginID] = st
	}
	st.sent++
	if failed {
		st.failed++
		st.lastError = errMsg
		st.lastAt = time.Now()
	}
}

// SendWebrtcCommandToPlugin relays a WebRTC signaling message from the mobile
// app to the plugin sandbox that owns the given device.
func (m *Manager) SendWebrtcCommandToPlugin(deviceID string, data map[string]any) error {
	device, err := m.reg.GetByID(deviceID)
	if err != nil {
		return err
	}
	if device.PluginID == "" {
		return fmt.Errorf("device %s has no plugin", deviceID)
	}

	m.mu.RLock()
	sb, ok := m.sandboxes[device.PluginID]
	m.mu.RUnlock()

	if !ok {
		return fmt.Errorf("plugin %s sandbox not running", device.PluginID)
	}

	return sb.SendWebrtcCommand(deviceID, data)
}
