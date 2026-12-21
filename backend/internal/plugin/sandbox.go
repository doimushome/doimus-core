package plugin

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/doimus/backend/internal/crypto"
	"github.com/doimus/backend/internal/registry"
)

// runnerJSNative is the Doimus native plugin runtime (runner-native.js). It runs
// in host mode: one process can serve several plugins, each addressed by
// plugin_id. Host owns the process; Sandbox is the per-plugin view onto it.
//
//go:embed shim/runner-native.js
var runnerJSNative []byte

// BackupRequest is a plugin's request for a hub backup archive. Passphrase is
// transient and must never be logged or persisted.
type BackupRequest struct {
	Mode       string
	Passphrase string
}

// BackupResult describes the archive written into the plugin's data directory.
type BackupResult struct {
	Path      string    `json:"path"`
	Filename  string    `json:"filename"`
	Size      int64     `json:"size"`
	CreatedAt time.Time `json:"created_at"`
	Mode      string    `json:"mode"`
}

// BackupBuilder writes a hub archive into destDir and returns its metadata.
type BackupBuilder func(req BackupRequest, destDir string) (BackupResult, error)

// SandboxConfig holds the configuration for a single plugin.
type SandboxConfig struct {
	PluginID    string
	PackageName string
	Config      string   // JSON string
	Permissions []string // declared plugin permissions; empty = unrestricted (legacy)
	NodePath    string
	InstallDir  string
	// DataDir is this plugin's own writable state directory (HOME / DOIMUS_DATA
	// / cwd for the child process). Empty when no data dir is configured.
	DataDir string
	// NodeHeapMB caps the plugin process's V8 old space. Values <= 0 fall back to
	// defaultNodeHeapMB.
	NodeHeapMB int
	Log        *slog.Logger

	// FrameStore receives MJPEG frames emitted by camera plugins.
	FrameStore *MJPEGStore

	// ImageStore receives static images emitted by plugins (weather icons, device photos, etc.).
	ImageStore *ImageStore

	// Callbacks — called from the host's read goroutine; must be non-nil.
	OnDevice          func(d *registry.Device)
	OnDeviceUpdate    func(deviceID string, state map[string]any)
	OnLog             func(level, message string)
	OnCrash           func(err error)
	OnWebrtcSignaling func(pluginID, deviceID string, data json.RawMessage)
	// OnFrameStored is called when a plugin produces image data. `live` is true
	// for an MJPEG stream frame (a camera's live view) and false for a stored
	// image (snapshot_latest, i.e. a captured event). The two are broadcast
	// under different events: a live frame only refreshes the live view, while a
	// stored image means the device's timeline changed.
	OnFrameStored func(pluginID, deviceID string, live bool)

	// OnWarning is called when a plugin reports a structured health/config
	// warning (e.g. missing vendor API permissions). code is a stable machine
	// identifier (e.g. "tuya_api_not_subscribed"); message is user-facing text.
	OnWarning func(pluginID, code, message string)

	// OnEventSubscribe answers an accepted subscribe_events with the marshalled
	// device graph (nil = nothing to send) so the plugin's mirror starts complete.
	OnEventSubscribe func() json.RawMessage

	// OnDeviceCommand services api.setDeviceValue after the devices:write gate.
	OnDeviceCommand func(sourcePluginID, deviceID, key string, value any)

	// OnBackupRequest services api.requestBackup after the explicit backup
	// permission gate.
	OnBackupRequest func(req BackupRequest) (BackupResult, error)
}

// Sandbox is the per-plugin view onto a Host process. It carries the plugin's
// configuration and callbacks and forwards protocol messages to (and from) the
// Node process. One Host serves one Sandbox.
type Sandbox struct {
	cfg             SandboxConfig
	host            *Host
	tmpDir          string // host transfer dir, copied at attach; guards payload paths
	mu              sync.Mutex
	eventSubscribed bool // plugin opted into device_event broadcasts

	// pluginLog logs messages the plugin reports about itself. Derived from
	// cfg.Log without stack traces: a stack of hub frames per plugin-reported
	// error is noise, and the hub's own errors keep theirs.
	pluginLog *slog.Logger
	// logDedup throttles repeated plugin log lines. See shouldEmitLog.
	logDedup logDedup

	// pendingActions correlates an outgoing action with its result. Guarded by
	// mu; see SendAction / resolveAction.
	pendingActions map[string]chan actionResult
	// pendingCommands correlates an outgoing device command with its
	// acknowledgement from the runner. Guarded by mu.
	pendingCommands map[string]chan commandResult
	// readyCh receives the runner's "started" reply (true = loaded).
	readyCh chan bool
	// backupBusy guards single-flight backup requests per plugin.
	backupBusy bool
	// lastStartError is the runner's most recent error message, surfaced by
	// WaitStarted so a plugin that fails to load reports why (e.g. a missing
	// module) instead of only "plugin failed to start". Guarded by mu.
	lastStartError string
}

// commandResult is a plugin's acknowledgement of one forwarded command.
type commandResult struct {
	ok  bool
	err string
}

// logDedup suppresses identical log lines for logDedupWindow. A process stuck in
// a retry loop otherwise writes several lines a second forever.
type logDedup struct {
	mu   sync.Mutex
	seen map[string]*logSeenEntry
}

// shouldEmit reports whether a line should be forwarded. The first occurrence
// within the window is emitted; identical repeats are counted and dropped, and
// the next emission after the window notes how many were swallowed.
func (d *logDedup) shouldEmit(key, message string) (string, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.seen == nil {
		d.seen = make(map[string]*logSeenEntry)
	}
	now := time.Now()
	entry, ok := d.seen[key]
	if ok {
		if now.Sub(entry.lastEmit) < logDedupWindow {
			entry.suppressed++
			return "", false
		}
		if entry.suppressed > 0 {
			message = fmt.Sprintf("%s (suppressed %d identical message(s))", message, entry.suppressed)
		}
	} else if len(d.seen) >= logDedupMaxEntries {
		// Drop the oldest entry so unique-message plugins stay bounded.
		var oldestKey string
		var oldest time.Time
		for k, e := range d.seen {
			if oldestKey == "" || e.lastEmit.Before(oldest) {
				oldestKey, oldest = k, e.lastEmit
			}
		}
		delete(d.seen, oldestKey)
	}
	d.seen[key] = &logSeenEntry{lastEmit: now}
	return message, true
}

// logDedupWindow is how long an identical plugin log line is suppressed after
// being emitted once. A plugin stuck in a retry loop otherwise writes several
// lines a second forever.
const logDedupWindow = 10 * time.Second

// logDedupMaxEntries bounds logSeen so a plugin emitting unique messages cannot
// grow it without limit.
const logDedupMaxEntries = 64

// defaultNodeHeapMB is the V8 old-space cap applied when a sandbox does not
// specify one. Matches the value documented in PRD §5.7 / PLUGIN.md.
const defaultNodeHeapMB = 100

type logSeenEntry struct {
	lastEmit   time.Time
	suppressed int
}

// incomingMessage is the envelope for messages from Node → Go. Every message
// names the plugin it came from so the host can route it.
type incomingMessage struct {
	Type            string          `json:"type"`
	PluginID        string          `json:"plugin_id,omitempty"`
	Device          json.RawMessage `json:"device,omitempty"`
	DeviceID        string          `json:"device_id,omitempty"`
	State           map[string]any  `json:"state,omitempty"`
	Key             string          `json:"key,omitempty"`
	Value           any             `json:"value,omitempty"`
	Error           string          `json:"error,omitempty"`
	Level           string          `json:"level,omitempty"`
	Message         string          `json:"message,omitempty"`
	CameraID        string          `json:"camera_id,omitempty"`
	JpegPath        string          `json:"jpeg_path,omitempty"`
	ImageKey        string          `json:"image_key,omitempty"`
	ImageMime       string          `json:"image_mime,omitempty"`
	ImagePath       string          `json:"image_path,omitempty"`
	WebrtcSignaling json.RawMessage `json:"webrtc_signaling,omitempty"`
	Code            string          `json:"code,omitempty"`
	// Action/command results (plugin → hub), replying to an outgoing "action"
	// or "command" message.
	ActionID  string          `json:"action_id,omitempty"`
	CommandID string          `json:"command_id,omitempty"`
	OK        *bool           `json:"ok,omitempty"`
	Result    json.RawMessage `json:"result,omitempty"`
	// Backup request (plugin → hub). Passphrase is transient and never logged.
	RequestID  string `json:"request_id,omitempty"`
	Mode       string `json:"mode,omitempty"`
	Passphrase string `json:"passphrase,omitempty"`
	// Memory heartbeat (plugin → hub): one reading per process, sent by the
	// runner. It names no plugin, so the host records it and attributes it to the
	// process's members rather than routing it.
	RSS       uint64 `json:"rss,omitempty"`
	HeapUsed  uint64 `json:"heap_used,omitempty"`
	HeapTotal uint64 `json:"heap_total,omitempty"`
}

// outgoingMessage is the envelope for messages from Go → Node.
type outgoingMessage struct {
	Type               string              `json:"type"`
	PluginID           string              `json:"plugin_id,omitempty"`
	Package            string              `json:"package,omitempty"`
	Config             string              `json:"config,omitempty"`
	Permissions        []string            `json:"permissions,omitempty"`
	DeviceID           string              `json:"device_id,omitempty"`
	Key                string              `json:"key,omitempty"`
	Value              any                 `json:"value,omitempty"`
	Tokens             any                 `json:"tokens,omitempty"`              // OAuth tokens for set_oauth_tokens message
	Provider           string              `json:"provider,omitempty"`            // OAuth provider key for set_oauth_tokens
	WebrtcSignaling    any                 `json:"webrtc_signaling,omitempty"`    // WebRTC command from mobile → plugin
	SourcePluginID     string              `json:"source_plugin_id,omitempty"`    // originating plugin for device_event
	State              map[string]any      `json:"state,omitempty"`               // device_event payload
	DeviceName         string              `json:"device_name,omitempty"`         // device_event: device display name
	DeviceType         registry.DeviceType `json:"device_type,omitempty"`         // device_event: device category
	DeviceCapabilities []string            `json:"device_capabilities,omitempty"` // device_event: device capability keys
	Action             string              `json:"action,omitempty"`              // plugin-defined action name
	ActionID           string              `json:"action_id,omitempty"`           // correlator for the result
	CommandID          string              `json:"command_id,omitempty"`          // correlator for a device command
	RequestID          string              `json:"request_id,omitempty"`          // correlator for a backup request
	OK                 *bool               `json:"ok,omitempty"`                  // backup_result success flag
	Result             json.RawMessage     `json:"result,omitempty"`              // backup_result payload
	Error              string              `json:"error,omitempty"`               // backup_result failure message
	Params             map[string]any      `json:"params,omitempty"`              // action parameters
	Devices            json.RawMessage     `json:"devices,omitempty"`             // device_snapshot: the full graph after a subscribe
}

// OAuthTokenData holds the OAuth tokens sent to the plugin sandbox.
type OAuthTokenData struct {
	AccessToken  string     `json:"access_token"`
	RefreshToken string     `json:"refresh_token"`
	TokenType    string     `json:"token_type"`
	ExpiresAt    *time.Time `json:"expires_at,omitempty"`
}

// NewSandbox creates a Sandbox; it is attached to a host by the manager.
func NewSandbox(cfg SandboxConfig) *Sandbox {
	return &Sandbox{cfg: cfg, readyCh: make(chan bool, 1)}
}

// setHost points this sandbox at its host (or nil when detached).
func (s *Sandbox) setHost(h *Host) {
	s.mu.Lock()
	s.host = h
	s.mu.Unlock()
}

// hostRef returns the host running this sandbox, or nil when it is detached.
func (s *Sandbox) hostRef() *Host {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.host
}

// Stop detaches this plugin from its host, which ends the process.
func (s *Sandbox) Stop() {
	s.mu.Lock()
	host := s.host
	s.mu.Unlock()
	if host != nil {
		host.Detach(s.cfg.PluginID)
	}
}

// pluginLogger returns the logger for messages a plugin reports about itself,
// derived from cfg.Log without stack traces. Derived lazily because a Sandbox is
// also built as a struct literal (tests), where the field would otherwise be nil.
func (s *Sandbox) pluginLogger() *slog.Logger {
	if s.pluginLog == nil {
		base := s.cfg.Log
		if base == nil {
			base = slog.New(slog.DiscardHandler)
		}
		// slog has no stack-trace option, so the plugin logger is the base
		// logger as it is — still without stack traces.
		s.pluginLog = base
	}
	return s.pluginLog
}

// shouldEmitLog decides whether a plugin-reported log line is worth forwarding.
// Throttled so a plugin stuck in a retry loop cannot flood stdout or the websocket.
func (s *Sandbox) shouldEmitLog(key string, message string) (string, bool) {
	return s.logDedup.shouldEmit(key, message)
}

// warn reports a structured warning to the host when a handler is registered.
func (s *Sandbox) warn(code, message string) {
	if s.cfg.OnWarning != nil {
		s.cfg.OnWarning(s.cfg.PluginID, code, message)
	}
}

// grants reports whether a declared permission list grants key. An empty list
// is the legacy unrestricted convention — plugins written before a capability
// became gated keep working, and declaring a list scopes to exactly that list.
func grants(keys []string, key string) bool {
	return len(keys) == 0 || slices.Contains(keys, key)
}

// hasPermission checks the key on the Go side of the sandbox boundary: the
// runner's own check is friendly reporting, not the security control — plugin
// code runs in the same Node process as the runner and can write protocol
// messages directly, so every capability gate must exist here.
func (s *Sandbox) hasPermission(key string) bool {
	return grants(s.cfg.Permissions, key)
}

// denyPermission logs and reports a Go-side capability denial. code mirrors
// the runner's "permission_denied" warning so the app renders one shape.
func (s *Sandbox) denyPermission(method, permission string) {
	s.cfg.Log.Warn("sandbox denied plugin capability",
		"plugin_id", s.cfg.PluginID,
		"method", method,
		"permission", permission,
	)
	s.warn("permission_denied", fmt.Sprintf(
		"Plugin attempted api.%s (requires the %q permission) without declaring it in package.json.",
		method, permission))
}

// send hands a message for this plugin to its host.
func (s *Sandbox) send(msg outgoingMessage) error {
	s.mu.Lock()
	host := s.host
	s.mu.Unlock()
	if host == nil {
		return fmt.Errorf("sandbox not attached to a host")
	}
	return host.send(s.cfg.PluginID, msg)
}

// WaitStarted waits for the runner to confirm the plugin loaded, bounded by
// timeout. A plugin whose start() blocks forever never sends the reply, so it
// times out instead of being reported as running. Returns nil for Sandboxes not
// attached to a host (test fixtures).
func (s *Sandbox) WaitStarted(timeout time.Duration) error {
	if s.readyCh == nil {
		return nil
	}
	var exited <-chan struct{}
	if h := s.hostRef(); h != nil {
		exited = h.Exited()
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case ok := <-s.readyCh:
		if !ok {
			s.mu.Lock()
			detail := s.lastStartError
			s.mu.Unlock()
			if detail != "" {
				if r := []rune(detail); len(r) > 300 {
					detail = string(r[:300]) + "…"
				}
				return fmt.Errorf("plugin failed to start: %s", detail)
			}
			return fmt.Errorf("plugin failed to start")
		}
		return nil
	case <-exited:
		return fmt.Errorf("plugin process exited during startup")
	case <-timer.C:
		return fmt.Errorf("plugin did not start within %s", timeout)
	}
}

// SendCommand forwards a device command and returns a channel that yields its
// result: nil when the plugin acknowledged it, or an error when the plugin
// rejected it or did not answer within timeout. The send itself happens
// synchronously so consecutive commands keep their order.
func (s *Sandbox) SendCommand(deviceID, key string, value any, timeout time.Duration) <-chan error {
	out := make(chan error, 1)
	id := crypto.RandomID()
	resCh := make(chan commandResult, 1)

	s.mu.Lock()
	if s.pendingCommands == nil {
		s.pendingCommands = make(map[string]chan commandResult)
	}
	s.pendingCommands[id] = resCh
	s.mu.Unlock()

	cleanup := func() {
		s.mu.Lock()
		delete(s.pendingCommands, id)
		s.mu.Unlock()
	}

	if err := s.send(outgoingMessage{
		Type:      "command",
		CommandID: id,
		DeviceID:  deviceID,
		Key:       key,
		Value:     value,
	}); err != nil {
		cleanup()
		out <- err
		close(out)
		return out
	}

	go func() {
		defer cleanup()
		defer close(out)
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		select {
		case res := <-resCh:
			if !res.ok {
				out <- fmt.Errorf("plugin rejected command %q: %s", key, res.err)
				return
			}
			out <- nil
		case <-timer.C:
			out <- fmt.Errorf("plugin did not acknowledge command %q within %s", key, timeout)
		}
	}()
	return out
}

// resolveCommand delivers a command acknowledgement to the waiting channel, if
// any. A late answer for a timed-out command is dropped.
func (s *Sandbox) resolveCommand(id string, ok bool, errMsg string) {
	if id == "" {
		return
	}
	s.mu.Lock()
	ch := s.pendingCommands[id]
	s.mu.Unlock()
	if ch == nil {
		return
	}
	select {
	case ch <- commandResult{ok: ok, err: errMsg}:
	default:
	}
}

// SetConfig pushes an updated JSON config string to the running Node process.
// The shim may use this to reload plugin settings without a full restart.
func (s *Sandbox) SetConfig(cfgJSON string) error {
	return s.send(outgoingMessage{Type: "set_config", Config: cfgJSON})
}

// SetOAuthTokens sends OAuth tokens for one provider to the plugin sandbox.
// The plugin can access them via api.getOAuthToken(provider).
func (s *Sandbox) SetOAuthTokens(provider string, tokens *OAuthTokenData) error {
	return s.send(outgoingMessage{Type: "set_oauth_tokens", Provider: provider, Tokens: tokens})
}

// SendWebrtcCommand relays a WebRTC signaling message from the mobile app to the plugin.
func (s *Sandbox) SendWebrtcCommand(deviceID string, data any) error {
	s.cfg.Log.Debug("sandbox sending webrtc_command",
		"plugin_id", s.cfg.PluginID,
		"device_id", deviceID,
	)
	return s.send(outgoingMessage{
		Type:            "webrtc_command",
		DeviceID:        deviceID,
		WebrtcSignaling: data,
	})
}

// handleMessage dispatches one message the host routed to this plugin. It is
// called from the host's read goroutine.
func (s *Sandbox) handleMessage(msg incomingMessage) {
	defer func() {
		if r := recover(); r != nil {
			s.cfg.Log.Error("panic handling sandbox message", "panic", r)
		}
	}()

	switch msg.Type {
	case "device_register":
		if len(msg.Device) == 0 {
			return
		}
		// SEC-08: Only log raw device payloads at DEBUG level — may contain vendor secrets.
		s.cfg.Log.Debug("sandbox raw accessory payload",
			"plugin_id", s.cfg.PluginID,
			"len", len(msg.Device),
		)
		// The shim speaks the same device shape as the registry, so the payload
		// is decoded straight into registry.Device — including its
		// unknown-field-preserving UnmarshalJSON.
		var dev registry.Device
		if err := json.Unmarshal(msg.Device, &dev); err != nil {
			s.cfg.Log.Warn("sandbox device payload parse error",
				"plugin_id", s.cfg.PluginID,
				"error", err,
			)
			return
		}
		if dev.State == nil {
			dev.State = map[string]any{}
		}
		if dev.Capabilities == nil {
			dev.Capabilities = []string{}
		}
		if dev.Metadata == nil {
			dev.Metadata = map[string]any{}
		}
		// Virtual devices are the cheap impersonation primitive; ids are
		// still policed by the manager's collision rules.
		if v, ok := dev.Metadata["virtual"]; ok && v == true {
			if !s.hasPermission("devices:virtual") {
				s.denyPermission("registerDevice({virtual:true})", "devices:virtual")
				return
			}
		}
		d := &dev
		s.cfg.Log.Debug("=== DEVICE REGISTERED ===",
			"plugin_id", s.cfg.PluginID,
			"device_id", d.ID,
			"device_name", d.Name,
			"device_type", string(d.Type),
			"capabilities", d.Capabilities,
			"state", d.State,
			"metadata", d.Metadata,
		)
		if svcInv, ok := d.Metadata["service_inventory"]; ok {
			// Debug: this is a verbose dump of an arbitrary vendor payload, on
			// every device registration.
			s.cfg.Log.Debug("service inventory",
				"device_id", d.ID,
				"device_name", d.Name,
				"services", svcInv,
			)
		}
		s.cfg.OnDevice(d)

	case "device_update":
		if msg.DeviceID == "" {
			return
		}
		s.cfg.OnDeviceUpdate(msg.DeviceID, msg.State)

	case "log":
		level := msg.Level
		if level == "" {
			level = "info"
		}
		// Throttle before OnLog so stdout and the websocket broadcast are fed by
		// this one funnel.
		message, emit := s.shouldEmitLog(level+"|"+msg.Message, msg.Message)
		if !emit {
			return
		}
		s.cfg.OnLog(level, message)
		switch level {
		case "debug":
			s.pluginLogger().Debug("plugin log",
				"plugin_id", s.cfg.PluginID,
				"level", level,
				"message", message,
			)
		case "warn", "warning":
			s.pluginLogger().Warn("plugin log",
				"plugin_id", s.cfg.PluginID,
				"level", level,
				"message", message,
			)
		case "error":
			s.pluginLogger().Error("plugin log",
				"plugin_id", s.cfg.PluginID,
				"level", level,
				"message", message,
			)
		default:
			// Plugin "info"-level logs are forwarded at DEBUG — they are typically
			// high-frequency telemetry (poll results, MQTT messages) with low signal.
			// Plugin "warn" and "error" are forwarded at their native levels.
			s.pluginLogger().Debug("plugin log",
				"plugin_id", s.cfg.PluginID,
				"level", level,
				"message", message,
			)
		}

	case "started":
		ok := msg.OK == nil || *msg.OK
		if s.readyCh != nil {
			select {
			case s.readyCh <- ok:
			default:
			}
		}

	case "command_result":
		ok := msg.OK == nil || *msg.OK
		s.resolveCommand(msg.CommandID, ok, msg.Error)

	case "action_result":
		ok := true
		if msg.OK != nil {
			ok = *msg.OK
		}
		s.resolveAction(msg.ActionID, ok, msg.Result, msg.Error)

	case "error":
		s.mu.Lock()
		s.lastStartError = msg.Message
		s.mu.Unlock()
		message, emit := s.shouldEmitLog("error|"+msg.Message, msg.Message)
		if !emit {
			return
		}
		s.pluginLogger().Error("plugin error", "plugin_id", s.cfg.PluginID, "message", message)
		s.cfg.OnLog("error", message)

	case "mjpeg_frame":
		if !s.hasPermission("camera") {
			s.denyPermission("sendMjpegFrame", "camera")
			return
		}
		if msg.CameraID == "" {
			s.cfg.Log.Warn("mjpeg_frame rejected: missing camera_id",
				"plugin_id", s.cfg.PluginID,
			)
			return
		}
		if msg.DeviceID == "" {
			s.cfg.Log.Warn("mjpeg_frame rejected: missing device_id",
				"plugin_id", s.cfg.PluginID,
				"camera_id", msg.CameraID,
			)
			return
		}
		jpeg, err := s.readPayloadFile(msg.JpegPath)
		if err != nil {
			s.cfg.Log.Warn("invalid mjpeg_frame payload",
				"plugin_id", s.cfg.PluginID,
				"camera_id", msg.CameraID,
				"error", err,
			)
			return
		}
		if s.cfg.FrameStore != nil {
			if len(jpeg) > maxFrameSize {
				s.cfg.Log.Warn("mjpeg_frame dropped: exceeds max size",
					"plugin_id", s.cfg.PluginID,
					"device_id", msg.DeviceID,
					"size", len(jpeg),
					"max_size", maxFrameSize,
				)
				return
			}
			s.cfg.FrameStore.StoreFrame(s.cfg.PluginID, msg.DeviceID, jpeg)
			if s.cfg.OnFrameStored != nil {
				s.cfg.OnFrameStored(s.cfg.PluginID, msg.DeviceID, true)
			}
			// Debug, not Info: this fires once per frame, so a camera at 5fps
			// emits 5 lines/second forever. Hub-emitted logs also bypass the
			// logDedup that protects against repeated plugin messages.
			s.cfg.Log.Debug("mjpeg_frame stored",
				"plugin_id", s.cfg.PluginID,
				"device_id", msg.DeviceID,
				"camera_id", msg.CameraID,
				"size", len(jpeg),
			)
		}

	case "image":
		if !s.hasPermission("camera") {
			s.denyPermission("updateDeviceImage", "camera")
			return
		}
		if msg.DeviceID == "" || msg.ImageKey == "" {
			return
		}
		mime := msg.ImageMime
		if mime == "" {
			mime = "image/png"
		}
		data, err := s.readPayloadFile(msg.ImagePath)
		if err != nil {
			s.cfg.Log.Warn("invalid image payload",
				"plugin_id", s.cfg.PluginID,
				"device_id", msg.DeviceID,
				"image_key", msg.ImageKey,
				"error", err,
			)
			return
		}
		if s.cfg.ImageStore != nil {
			if !s.cfg.ImageStore.StoreImage(s.cfg.PluginID, msg.DeviceID, msg.ImageKey, mime, data) {
				s.cfg.Log.Warn("image dropped: exceeds max size or empty",
					"plugin_id", s.cfg.PluginID,
					"device_id", msg.DeviceID,
					"image_key", msg.ImageKey,
					"size", len(data),
				)
			}
		}
		// Fire OnFrameStored so the mobile app gets a frame_updated WS event
		// and can refresh the snapshot. This is the path used by Tuya cameras
		// (api.updateDeviceImage), whereas mjpeg_frame is used by cameras that
		// send raw MJPEG streams.
		if s.cfg.OnFrameStored != nil && msg.ImageKey == "snapshot_latest" {
			s.cfg.OnFrameStored(s.cfg.PluginID, msg.DeviceID, false)
		}

	case "subscribe_events":
		if !s.hasPermission("devices:read") {
			s.denyPermission("subscribeDeviceEvents", "devices:read")
			return
		}
		s.mu.Lock()
		s.eventSubscribed = true
		s.mu.Unlock()
		s.cfg.Log.Debug("plugin subscribed to device events",
			"plugin_id", s.cfg.PluginID)
		if s.cfg.OnEventSubscribe != nil {
			if raw := s.cfg.OnEventSubscribe(); raw != nil {
				if err := s.send(outgoingMessage{Type: "device_snapshot", Devices: raw}); err != nil {
					s.cfg.Log.Warn("device_snapshot not delivered",
						"plugin_id", s.cfg.PluginID, "error", err)
				}
			}
		}

	case "device_command":
		if msg.DeviceID == "" {
			return
		}
		if !s.hasPermission("devices:write") {
			s.denyPermission("setDeviceValue", "devices:write")
			return
		}
		if s.cfg.OnDeviceCommand != nil {
			s.cfg.OnDeviceCommand(s.cfg.PluginID, msg.DeviceID, msg.Key, msg.Value)
		}

	case "webrtc_signaling":
		if !s.hasPermission("camera") {
			s.denyPermission("sendWebrtcSignaling", "camera")
			return
		}
		if msg.DeviceID == "" {
			s.cfg.Log.Warn("webrtc_signaling dropped: missing device_id",
				"plugin_id", s.cfg.PluginID)
			return
		}
		if s.cfg.OnWebrtcSignaling != nil {
			s.cfg.OnWebrtcSignaling(s.cfg.PluginID, msg.DeviceID, msg.WebrtcSignaling)
		}

	case "plugin_warning":
		// An empty code is the documented way for a plugin to retract a warning
		// it raised earlier (a channel that healed itself, say), so it is
		// forwarded rather than dropped; setWarning dedups identical reports.
		if s.cfg.OnWarning != nil {
			s.cfg.OnWarning(s.cfg.PluginID, msg.Code, msg.Message)
		}

	case "backup_request":
		s.handleBackupRequest(msg)

	}
}

// handleBackupRequest services api.requestBackup. The backup permission is
// strict opt-in: unlike legacy keys, an empty permission list does not grant
// it, because an archive can expose the hub's database and configuration.
func (s *Sandbox) handleBackupRequest(msg incomingMessage) {
	if msg.RequestID == "" {
		s.cfg.Log.Warn("backup_request dropped: missing request_id", "plugin_id", s.cfg.PluginID)
		return
	}
	if !slices.Contains(s.cfg.Permissions, "backup") {
		s.denyPermission("requestBackup", "backup")
		s.replyBackup(msg.RequestID, false, nil, `api.requestBackup requires the "backup" permission`)
		return
	}
	if s.cfg.OnBackupRequest == nil {
		s.replyBackup(msg.RequestID, false, nil, "backup is unavailable")
		return
	}

	s.mu.Lock()
	if s.backupBusy {
		s.mu.Unlock()
		s.replyBackup(msg.RequestID, false, nil, "a backup is already in progress")
		return
	}
	s.backupBusy = true
	s.mu.Unlock()

	req := BackupRequest{Mode: msg.Mode, Passphrase: msg.Passphrase}
	s.cfg.Log.Info("plugin backup requested", "plugin_id", s.cfg.PluginID, "mode", req.Mode)
	go func() {
		defer func() {
			s.mu.Lock()
			s.backupBusy = false
			s.mu.Unlock()
		}()
		res, err := s.cfg.OnBackupRequest(req)
		if err != nil {
			s.cfg.Log.Error("plugin backup failed", "plugin_id", s.cfg.PluginID, "error", err)
			s.replyBackup(msg.RequestID, false, nil, err.Error())
			return
		}
		raw, err := json.Marshal(res)
		if err != nil {
			s.replyBackup(msg.RequestID, false, nil, "failed to encode backup result")
			return
		}
		s.replyBackup(msg.RequestID, true, raw, "")
	}()
}

func (s *Sandbox) replyBackup(requestID string, ok bool, result json.RawMessage, errMsg string) {
	if err := s.send(outgoingMessage{
		Type:      "backup_result",
		RequestID: requestID,
		OK:        &ok,
		Result:    result,
		Error:     errMsg,
	}); err != nil {
		s.cfg.Log.Warn("backup_result not delivered",
			"plugin_id", s.cfg.PluginID, "error", err)
	}
}

func (s *Sandbox) readPayloadFile(filePath string) ([]byte, error) {
	if s.tmpDir == "" {
		return nil, fmt.Errorf("binary payload transport is unavailable")
	}
	root, err := filepath.Abs(s.tmpDir)
	if err != nil {
		return nil, fmt.Errorf("resolve sandbox temp dir: %w", err)
	}
	target, err := filepath.Abs(filePath)
	if err != nil {
		return nil, fmt.Errorf("resolve payload file path: %w", err)
	}
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return nil, fmt.Errorf("resolve payload file path: %w", err)
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return nil, fmt.Errorf("payload file path escapes sandbox temp dir")
	}
	data, err := os.ReadFile(target)
	if err != nil {
		return nil, fmt.Errorf("read payload file: %w", err)
	}
	_ = os.Remove(target)
	return data, nil
}

// SendDeviceEvent sends a device_event message to the plugin (non-blocking).
// The device's display metadata (name, type, capabilities) travels with the
// state so subscribers don't have to look the device up themselves.
func (s *Sandbox) SendDeviceEvent(dev *registry.Device, sourcePluginID string, state map[string]any) {
	err := s.send(outgoingMessage{
		Type:               "device_event",
		DeviceID:           dev.ID,
		SourcePluginID:     sourcePluginID,
		DeviceName:         dev.Name,
		DeviceType:         dev.Type,
		DeviceCapabilities: dev.Capabilities,
		State:              state,
	})
	if err != nil {
		// A dropped event is a real delivery failure (the plugin's buffer is
		// full), not routine noise — surface it.
		s.cfg.Log.Warn("sandbox device_event not delivered",
			"plugin_id", s.cfg.PluginID,
			"error", err)
	}
}

// IsEventSubscribed returns true if the plugin subscribed to device events.
func (s *Sandbox) IsEventSubscribed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.eventSubscribed
}
