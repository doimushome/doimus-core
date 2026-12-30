// Package pushrelay delivers Doimus notifications through the hosted relay at
// push.doimus.com.
//
// Push is hub infrastructure rather than a plugin: the hub's signing key is a
// secret that belongs in the hub's encrypted config, not in a plugin's
// user-visible config form. The hub generates its own Ed25519 keypair, enrolls
// only the public key with the relay, and signs each request — the private key
// never crosses the wire, so there is no shared secret for the relay (or a
// database leak on either side) to expose. The provider keys never touch the
// hub at all.
package pushrelay

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	neturl "net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/doimus/backend/internal/i18n"
	"github.com/doimus/backend/internal/presence"
	"github.com/doimus/backend/internal/registry"
)

// DefaultURL is the hosted relay. Override for a self-hosted one.
const DefaultURL = "https://push.doimus.com"

// Encrypted config keys. Stored through the registry's AES-256-GCM store, so the
// signing key is never readable from the database file alone.
const (
	configKeyEnabled        = "push_relay_enabled"
	configKeyURL            = "push_relay_url"
	configKeyHubID          = "push_relay_hub_id"
	configKeyPrivateKey     = "push_relay_private_key"
	configKeyRecoverySecret = "push_relay_recovery_secret"
	configKeyRules          = "push_relay_rules"
	configKeyPrefs          = "push_relay_prefs"
)

const (
	queueSize      = 64
	requestTimeout = 15 * time.Second
	maxAttempts    = 3
)

// Rule matches a device state change. A notification fires when a changed key
// equals Value, so "doorbell:true" matches the moment a doorbell starts ringing.
type Rule struct {
	DeviceID string `json:"device_id,omitempty"`
	Key      string `json:"key"`
	Value    string `json:"value"`
}

// Config is the hub-local push configuration.
//
// PrivateKey is the hub's Ed25519 private key, base64url-encoded (the 64-byte
// seed+public form Go's ed25519.PrivateKey marshals to). It is a hub-generated
// secret, never issued by the relay: the relay stores only the public half.
//
// RecoverySecret is a stable hub-generated capability, independent of the
// Ed25519 identity. Unlike HubID/PrivateKey it is NOT cleared when push is
// disabled: it is what authorizes moving this hub's device tokens to the fresh
// hub id minted on re-enroll, so it must survive that identity reset.
type Config struct {
	Enabled        bool
	RelayURL       string
	HubID          string
	PrivateKey     string
	RecoverySecret string
	Rules          []Rule
	Prefs          Preferences
}

// Enrolled reports whether the hub holds a relay identity it can sign with.
func (c Config) Enrolled() bool { return c.PrivateKey != "" && c.HubID != "" }

// signingKey parses the stored private key. An empty or malformed value means
// the hub has no usable credential and cannot authenticate.
func (c Config) signingKey() (ed25519.PrivateKey, bool) {
	return decodePrivateKey(c.PrivateKey)
}

func decodePrivateKey(encoded string) (ed25519.PrivateKey, bool) {
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil || len(raw) != ed25519.PrivateKeySize {
		return nil, false
	}
	return ed25519.PrivateKey(raw), true
}

// Device is a push token registered by the mobile app.
//
// The latest one is remembered even while the hub cannot forward it, so that
// enrollment and token registration can happen in either order: enabling push
// and the OS handing the app a token fire almost together, and a token that
// lands while the relay key is still being minted would otherwise be dropped
// with no way for the app to know to resend it.
type Device struct {
	Token    string
	Platform string
}

// Notification is a single push to send.
type Notification struct {
	Title    string            `json:"title"`
	Body     string            `json:"body"`
	Data     map[string]string `json:"data,omitempty"`
	Platform string            `json:"platform,omitempty"`
	Urgent   bool              `json:"urgent,omitempty"`
}

// Status is a snapshot for the API, with the key never included. Categories is
// the static catalog the app renders toggles from; Preferences is the current
// selection.
type Status struct {
	Enabled     bool            `json:"enabled"`
	RelayURL    string          `json:"relay_url"`
	HubID       string          `json:"hub_id"`
	Enrolled    bool            `json:"enrolled"`
	Rules       []Rule          `json:"rules"`
	Preferences Preferences     `json:"preferences"`
	Categories  []AlertCategory `json:"categories"`
	Queued      int             `json:"queued"`
	// PresenceAvailable reports whether the hub has a presence feeder, so the
	// app can tell whether the away-only filter can do anything at all.
	PresenceAvailable bool `json:"presence_available"`
}

// Client owns the relay credentials, the outbound queue and the retry policy.
type Client struct {
	store  *registry.Store
	log    *slog.Logger
	client *http.Client

	mu  sync.RWMutex
	cfg Config
	// pendingKey is a keypair presented to the relay by an enrollment attempt
	// whose reply never arrived. It is kept in memory only and reused on the
	// next attempt, so a lost response does not mint a second identity.
	pendingKey    string
	pendingPublic string
	// device is the last token the app registered, kept until it can be
	// forwarded (or replaced by a newer one).
	device Device

	// lastState is the most recent value observed per device and state key. It
	// is what makes notifications edge-triggered: a poller re-reporting an
	// already-open window changes nothing and must not notify again.
	stateMu   sync.Mutex
	lastState map[string]map[string]string

	// lastSent records when a notification was last queued per device and state
	// key, so a device that declares a cooldown notifies at most once per
	// window. Keyed by device *and* key: a debounced motion alert must not
	// silence a doorbell on the same camera.
	sentMu   sync.Mutex
	lastSent map[string]map[string]time.Time

	queue  chan Notification
	stopCh chan struct{}
	doneCh chan struct{}
	once   sync.Once
}

// New loads the stored configuration and starts the sender.
func New(store *registry.Store, log *slog.Logger) *Client {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}

	c := &Client{
		store:     store,
		log:       log,
		client:    &http.Client{Timeout: requestTimeout},
		queue:     make(chan Notification, queueSize),
		stopCh:    make(chan struct{}),
		doneCh:    make(chan struct{}),
		lastState: loadLastState(store),
		lastSent:  make(map[string]map[string]time.Time),
	}

	if cfg, err := c.load(); err != nil {
		c.log.Warn("push relay: load config", "error", err)
	} else {
		c.cfg = cfg
	}

	// Ensure the stable recovery/transfer secret exists for both new and
	// already-enrolled hubs, so the next token write registers its hash with the
	// relay and a later re-enroll can authorize the token move.
	if err := c.ensureRecoverySecret(); err != nil {
		c.log.Warn("push relay: recovery secret", "error", err)
	}

	go c.loop()
	return c
}

// Stop drains and shuts the sender down. Safe to call more than once.
func (c *Client) Stop() {
	c.once.Do(func() {
		close(c.stopCh)
		<-c.doneCh
	})
}

// ─── Configuration ───────────────────────────────────────────────────────────

func (c *Client) load() (Config, error) {
	enabled, _ := c.store.GetEncryptedConfig(configKeyEnabled)
	url, _ := c.store.GetEncryptedConfig(configKeyURL)
	hubID, _ := c.store.GetEncryptedConfig(configKeyHubID)
	privateKey, _ := c.store.GetEncryptedConfig(configKeyPrivateKey)
	recoverySecret, _ := c.store.GetEncryptedConfig(configKeyRecoverySecret)
	rules, _ := c.store.GetEncryptedConfig(configKeyRules)
	prefs, _ := c.store.GetEncryptedConfig(configKeyPrefs)

	cfg := Config{
		Enabled:        enabled == "true",
		RelayURL:       strings.TrimSpace(url),
		HubID:          strings.TrimSpace(hubID),
		PrivateKey:     strings.TrimSpace(privateKey),
		RecoverySecret: strings.TrimSpace(recoverySecret),
	}
	if cfg.RelayURL == "" {
		cfg.RelayURL = DefaultURL
	}
	if rules != "" {
		if err := json.Unmarshal([]byte(rules), &cfg.Rules); err != nil {
			return cfg, fmt.Errorf("parse rules: %w", err)
		}
	}
	if prefs != "" {
		if err := json.Unmarshal([]byte(prefs), &cfg.Prefs); err != nil {
			return cfg, fmt.Errorf("parse preferences: %w", err)
		}
	}
	return cfg, nil
}

// Status returns the current configuration without the API key.
func (c *Client) Status() Status {
	c.mu.RLock()
	defer c.mu.RUnlock()

	_, presenceKnown := c.presenceState()
	return Status{
		Enabled:           c.cfg.Enabled,
		RelayURL:          c.cfg.RelayURL,
		HubID:             c.cfg.HubID,
		Enrolled:          c.cfg.Enrolled(),
		Rules:             c.cfg.Rules,
		Preferences:       c.cfg.Prefs,
		Categories:        localizeCategories(c.cfg.Prefs.Language),
		Queued:            len(c.queue),
		PresenceAvailable: presenceKnown,
	}
}

// SetLanguage records the app language for hub-composed notification copy and
// persists it with the preferences. Empty or unknown tags fall back to English.
func (c *Client) SetLanguage(code string) {
	lang := i18n.Normalize(code)
	c.mu.Lock()
	if c.cfg.Prefs.Language == lang {
		c.mu.Unlock()
		return
	}
	c.cfg.Prefs.Language = lang
	prefs := c.cfg.Prefs
	c.mu.Unlock()
	encoded, err := json.Marshal(prefs)
	if err == nil {
		err = c.store.SetEncryptedConfig(configKeyPrefs, string(encoded))
	}
	if err != nil {
		c.log.Warn("push relay: save language", "error", err)
	}
}

// Config returns the full configuration including the relay key, for internal
// callers that need to amend and save it. Never serialise this to a client —
// Status exists for that.
func (c *Client) Config() Config {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.cfg
}

// Configure persists a new configuration.
//
// Disabling deliberately clears the relay key: re-enabling therefore enrolls
// again, which doubles as the recovery path if the relay ever loses the hub.
func (c *Client) Configure(cfg Config) error {
	if cfg.RelayURL == "" {
		cfg.RelayURL = DefaultURL
	}

	if !cfg.Enabled {
		cfg.PrivateKey = ""
		cfg.HubID = ""
	}

	saves := map[string]string{
		configKeyEnabled:    strconv.FormatBool(cfg.Enabled),
		configKeyURL:        cfg.RelayURL,
		configKeyHubID:      cfg.HubID,
		configKeyPrivateKey: cfg.PrivateKey,
	}
	if len(cfg.Rules) > 0 {
		encoded, err := json.Marshal(cfg.Rules)
		if err != nil {
			return fmt.Errorf("encode rules: %w", err)
		}
		saves[configKeyRules] = string(encoded)
	} else {
		if err := c.store.DeleteEncryptedConfig(configKeyRules); err != nil {
			return fmt.Errorf("clear rules: %w", err)
		}
	}

	// Preferences survive disabling on purpose: switching push off and back on
	// should not silently reset what the user chose to be notified about.
	prefs := cfg.Prefs
	if prefs.Language != "" {
		prefs.Language = i18n.Normalize(prefs.Language)
		cfg.Prefs.Language = prefs.Language
	}
	if len(prefs.MutedDevices) > 0 || len(prefs.Categories) > 0 || prefs.QuietHours.Enabled || prefs.AwayOnly || prefs.AutomationRunNotifications != nil || prefs.Language != "" {
		encoded, err := json.Marshal(prefs)
		if err != nil {
			return fmt.Errorf("encode preferences: %w", err)
		}
		saves[configKeyPrefs] = string(encoded)
	} else {
		if err := c.store.DeleteEncryptedConfig(configKeyPrefs); err != nil {
			return fmt.Errorf("clear preferences: %w", err)
		}
	}

	for key, value := range saves {
		if err := c.store.SetEncryptedConfig(key, value); err != nil {
			return fmt.Errorf("save %s: %w", key, err)
		}
	}

	c.mu.Lock()
	// RecoverySecret is a stable capability that survives the disable/enable
	// identity reset. Callers that rebuild Config without it (e.g. Enroll's
	// partial literal) must not wipe the live value.
	if cfg.RecoverySecret == "" {
		cfg.RecoverySecret = c.cfg.RecoverySecret
	}
	c.cfg = cfg
	c.mu.Unlock()

	return nil
}

// ensureRecoverySecret generates the hub's stable recovery/transfer secret once
// and persists it in the encrypted store. Unlike the Ed25519 hub identity it is
// not cleared when push is disabled: it authorizes moving this hub's device
// tokens to the fresh hub id minted on re-enroll.
func (c *Client) ensureRecoverySecret() error {
	c.mu.RLock()
	existing := c.cfg.RecoverySecret
	c.mu.RUnlock()
	if existing != "" {
		return nil
	}

	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Errorf("generate recovery secret: %w", err)
	}
	secret := base64.RawURLEncoding.EncodeToString(buf)

	if err := c.store.SetEncryptedConfig(configKeyRecoverySecret, secret); err != nil {
		return fmt.Errorf("persist recovery secret: %w", err)
	}

	c.mu.Lock()
	if c.cfg.RecoverySecret == "" {
		c.cfg.RecoverySecret = secret
	}
	c.mu.Unlock()
	return nil
}

// ─── Relay calls ─────────────────────────────────────────────────────────────

// Enroll registers this hub with the relay and stores the key it returns.
//
// The hub generates its own Ed25519 keypair and presents only the public key;
// the relay assigns the hub id, so it cannot be squatted, and no fleet-wide
// credential is involved — which is what makes this safe to ship. The private
// key never leaves the hub.
func (c *Client) Enroll(ctx context.Context) error {
	c.mu.Lock()
	if c.cfg.Enrolled() {
		c.mu.Unlock()
		return nil
	}
	relayURL := c.cfg.RelayURL
	enabled := c.cfg.Enabled
	pending := c.pendingKey
	pendingPublic := c.pendingPublic
	c.mu.Unlock()

	if !enabled {
		return fmt.Errorf("push is not enabled")
	}

	// The stable recovery secret must exist before the first token registration:
	// the relay stores its hash then, and it authorizes the token move if this
	// identity is later reset and re-enrolled.
	if err := c.ensureRecoverySecret(); err != nil {
		c.log.Warn("push relay: recovery secret", "error", err)
	}

	// A keypair presented by an earlier failed enrollment attempt is reused, not
	// regenerated: the relay may have recorded the public key before the reply
	// was lost, and re-presenting a different one would fail as a duplicate hub.
	var privateKey ed25519.PrivateKey
	if pending != "" {
		if parsed, ok := decodePrivateKey(pending); ok {
			privateKey = parsed
		}
	}
	if privateKey == nil {
		_, generated, err := ed25519.GenerateKey(nil)
		if err != nil {
			return fmt.Errorf("generate signing key: %w", err)
		}
		privateKey = generated
	}
	privateKeyB64 := base64.RawURLEncoding.EncodeToString(privateKey)
	publicKeyB64 := base64.RawURLEncoding.EncodeToString(privateKey.Public().(ed25519.PublicKey))
	if pending == "" || pendingPublic != publicKeyB64 {
		c.mu.Lock()
		c.pendingKey = privateKeyB64
		c.pendingPublic = publicKeyB64
		c.mu.Unlock()
	}

	var result struct {
		HubID string `json:"hub_id"`
	}
	if err := c.do(ctx, http.MethodPost, relayURL+"/v1/enroll", map[string]string{"public_key": publicKeyB64}, &result); err != nil {
		return fmt.Errorf("enroll: %w", err)
	}
	if result.HubID == "" {
		return fmt.Errorf("enroll: relay returned no hub id")
	}

	if err := c.Configure(Config{Enabled: true, RelayURL: relayURL, HubID: result.HubID, PrivateKey: privateKeyB64, Rules: c.Rules(), Prefs: c.Prefs()}); err != nil {
		return fmt.Errorf("store relay credential: %w", err)
	}

	c.mu.Lock()
	c.pendingKey = ""
	c.pendingPublic = ""
	c.mu.Unlock()

	c.log.Info("push relay: enrolled", "hub_id", result.HubID)

	// A device may have registered while enrollment was in flight. Re-enrolling
	// also mints a fresh hub id, so a token forwarded under the previous one is
	// orphaned — replaying the remembered token moves it to this hub.
	c.forwardRememberedDevice(ctx)

	return nil
}

// RegisterDevice records a device token and forwards it to the relay.
//
// When the hub cannot forward yet — push disabled, or enabled but still waiting
// on the relay key — the token is remembered instead of rejected: [Enroll]
// replays it the moment the credential exists. Failing here would leave the
// relay with no token and the app with no error it can act on.
func (c *Client) RegisterDevice(ctx context.Context, token, platform string) error {
	c.mu.Lock()
	c.device = Device{Token: token, Platform: platform}
	enabled, enrolled := c.cfg.Enabled, c.cfg.Enrolled()
	c.mu.Unlock()

	if !enabled || !enrolled {
		return nil
	}

	return c.pushDevice(ctx, Device{Token: token, Platform: platform})
}

// pushDevice performs the relay call for an already-remembered token.
func (c *Client) pushDevice(ctx context.Context, device Device) error {
	c.mu.RLock()
	relayURL, cfg := c.cfg.RelayURL, c.cfg
	c.mu.RUnlock()

	if !cfg.Enrolled() {
		return fmt.Errorf("hub is not enrolled with the push relay")
	}

	body := map[string]string{
		"token":           device.Token,
		"platform":        device.Platform,
		"recovery_secret": cfg.RecoverySecret,
	}
	if err := c.doSigned(ctx, http.MethodPost, relayURL+"/v1/register", cfg, body, nil); err != nil {
		return fmt.Errorf("register device: %w", err)
	}
	return nil
}

// UnregisterDevice removes a device token from the relay. Calling it while the
// hub is not enrolled is a no-op: without a relay identity the hub cannot be
// sending to that token anyway. The in-memory token remembered for a later
// enrollment is dropped when it matches, so a disconnected phone is not
// re-registered by a future enrollment.
func (c *Client) UnregisterDevice(ctx context.Context, token, platform string) error {
	c.mu.Lock()
	if c.device.Token == token && c.device.Platform == platform {
		c.device = Device{}
	}
	relayURL, cfg := c.cfg.RelayURL, c.cfg
	c.mu.Unlock()

	if !cfg.Enrolled() {
		return nil
	}

	body := map[string]string{
		"token":    token,
		"platform": platform,
	}
	if err := c.doSigned(ctx, http.MethodPost, relayURL+"/v1/unregister", cfg, body, nil); err != nil {
		return fmt.Errorf("unregister device: %w", err)
	}
	return nil
}

// forwardRememberedDevice replays the remembered token, if any, once the hub
// has a key — a token that arrived mid-enrollment would otherwise be stranded.
func (c *Client) forwardRememberedDevice(ctx context.Context) {
	c.mu.RLock()
	device := c.device
	c.mu.RUnlock()

	if device.Token == "" {
		return
	}

	if err := c.pushDevice(ctx, device); err != nil {
		c.log.Warn("push relay: forward remembered device token", "error", err)
		return
	}
	c.log.Info("push relay: device token forwarded after enrollment")
}

// Send delivers a notification immediately, bypassing the queue.
func (c *Client) Send(ctx context.Context, n Notification) error {
	c.mu.RLock()
	relayURL, cfg := c.cfg.RelayURL, c.cfg
	c.mu.RUnlock()

	if !cfg.Enabled {
		return fmt.Errorf("push is not enabled")
	}
	if !cfg.Enrolled() {
		return fmt.Errorf("hub is not enrolled with the push relay")
	}

	var result struct {
		Tokens int `json:"tokens"`
		Sent   int `json:"sent"`
		Failed int `json:"failed"`
		Pruned int `json:"pruned"`
	}
	if err := c.doSigned(ctx, http.MethodPost, relayURL+"/v1/send", cfg, n, &result); err != nil {
		return fmt.Errorf("send: %w", err)
	}

	// The relay answers 200 even when it has no device to deliver to, so these
	// counts — not the status code — are what says a send actually went
	// somewhere.
	if result.Tokens == 0 {
		c.log.Warn("push relay: no registered devices to deliver to", "title", n.Title)
	} else {
		c.log.Info("push relay: sent",
			"title", n.Title,
			"tokens", result.Tokens,
			"sent", result.Sent,
			"failed", result.Failed,
			"pruned", result.Pruned,
		)
	}
	return nil
}

// Notify queues a notification. It never blocks: the queue is bounded, and a
// full queue drops the notification with a log line rather than stalling the
// caller — which for a device event is the sandbox read loop.
func (c *Client) Notify(n Notification) {
	c.mu.RLock()
	enabled, enrolled := c.cfg.Enabled, c.cfg.Enrolled()
	c.mu.RUnlock()

	if !enabled || !enrolled {
		return
	}

	select {
	case c.queue <- n:
	default:
		c.log.Warn("push relay: queue full, dropping notification", "title", n.Title)
	}
}

// HandleStateChange queues a notification for each effective rule that a device
// has just moved into. Designed to be called from the registry's OnStateChange
// hook, which fires on every plugin update — so the work here is deciding what
// actually changed: a poller that keeps reporting an already-open window must
// not notify again on every poll.
func (c *Client) HandleStateChange(deviceID string, state map[string]any) {
	// Recorded before the mute check so a muted device's baseline stays current
	// and it does not fire a stale alert the moment it is unmuted.
	changed := c.changedRules(deviceID, state, matchingRules(c.EffectiveRules(), deviceID, state))

	prefs := c.Prefs()
	if prefs.IsMuted(deviceID) {
		return
	}

	// Nothing can be delivered, so there is nothing to cool down either: a
	// window started here would silence the first alert after push is switched
	// on.
	if !c.canPush() {
		return
	}

	// One lookup for both the identity used in the notification and the
	// cooldown the device declares.
	device, err := c.store.GetDeviceByID(deviceID)
	if err != nil {
		device = nil
	}
	var name, room string
	var cooldown *CooldownSpec
	privacyOn := false
	if device != nil {
		name, room = device.Name, device.Room
		cooldown = ParseCooldownSpec(device.Metadata)
		privacyOn = privacyModeOn(device.State)
	}

	for _, rule := range changed {
		// Quiet hours and away-only are checked per rule, after the mute veto, so
		// a safety key can still bypass them.
		if !c.allow(rule.Key, prefs) {
			c.log.Debug("push relay: notification suppressed",
				"device_id", deviceID, "state_key", rule.Key)
			continue
		}

		// A camera whose lens is covered has nothing to see, so a motion alert
		// from it is noise. The privacy state is the one the app shows, so the
		// veto follows what the user actually set — including a camera that was
		// masked after it last answered.
		if rule.Key == "motion" && privacyOn {
			c.log.Debug("push relay: notification suppressed — camera is in privacy mode",
				"device_id", deviceID, "state_key", rule.Key)
			continue
		}

		now := time.Now()
		// A cooldown is the device's own claim that its signal repeats itself
		// (a battery camera whose motion flag is really reachability). Only the
		// notification is held back: the state change already reached the app.
		if window := cooldown.Window(rule.Key); window > 0 && !isSafetyKey(rule.Key) {
			if c.inCooldown(deviceID, rule.Key, window, now) {
				c.log.Debug("push relay: notification debounced",
					"device_id", deviceID,
					"state_key", rule.Key,
					"cooldown", window)
				continue
			}
		}

		c.Notify(Notification{
			Title:  notificationTitle(name, room),
			Body:   notificationBody(rule, name, room, prefs.Language),
			Data:   map[string]string{"deviceId": deviceID, "stateKey": rule.Key},
			Urgent: isSafetyKey(rule.Key),
		})
		c.markSent(deviceID, rule.Key, now)
	}
}

// privacyModeOn reports whether a device's state says its lens is covered.
// The state is the one the app shows, so the veto follows what the user
// actually set.
func privacyModeOn(state map[string]any) bool {
	switch canonicalValue(state["privacy_mode"]) {
	case "true", "1":
		return true
	}
	return false
}

// canPush reports whether a notification can actually be delivered right now.
// The cooldown must not start for a notification that was never queued,
// otherwise switching push on would silence the first alert for a whole window.
func (c *Client) canPush() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.cfg.Enabled && c.cfg.Enrolled()
}

// inCooldown reports whether a notification for this device and key was already
// sent inside the declared window.
func (c *Client) inCooldown(deviceID, key string, window time.Duration, now time.Time) bool {
	c.sentMu.Lock()
	defer c.sentMu.Unlock()

	last, ok := c.lastSent[deviceID][key]
	if !ok {
		return false
	}
	return now.Sub(last) < window
}

// markSent records that a notification was queued for this device and key, so
// the next one inside the window is held back.
func (c *Client) markSent(deviceID, key string, at time.Time) {
	c.sentMu.Lock()
	defer c.sentMu.Unlock()

	byKey, ok := c.lastSent[deviceID]
	if !ok {
		byKey = make(map[string]time.Time)
		c.lastSent[deviceID] = byKey
	}
	byKey[key] = at
}

// allow reports whether a notification for a state key should be delivered, given
// the quiet-hours window and the away-only filter. Safety keys always pass, so a
// leak never waits for morning. While-home keys (doorbell, contact, locked) still
// notify when somebody is home, but still respect quiet hours.
func (c *Client) allow(key string, prefs Preferences) bool {
	if isSafetyKey(key) {
		return true
	}
	if prefs.QuietHours.InQuietHours(time.Now()) {
		return false
	}
	if prefs.AwayOnly {
		if isWhileHomeKey(key) {
			return true
		}
		if home, known := c.presenceState(); known && home {
			return false
		}
	}
	return true
}

// presenceState reports whether somebody is home from the hub's presence
// feeders (see presence.IsPresenceFeeder: BLE, LAN and every other feeder that
// declares the presence_feeder capability, plus pre-marker feeders). A generic
// PIR occupancy sensor is not a person tracker and must not drive this.
//
// known is false when the hub has no such sensor, so the caller can leave the
// away-only filter inert rather than suppress every notification on a home whose
// presence simply cannot be determined.
func (c *Client) presenceState() (home bool, known bool) {
	devices, err := c.store.GetAllDevices()
	if err != nil {
		return false, false
	}
	for _, device := range devices {
		if !presence.IsPresenceFeeder(device) {
			continue
		}
		known = true
		// The BLE presence plugin reports numeric 1/0, but a bool is equally
		// plausible, so accept either shape. An absent key canonicalises to
		// "null" and matches neither.
		switch canonicalValue(device.State["occupancy"]) {
		case "1", "true":
			return true, true
		}
	}
	return false, known
}

// changedRules records the values just seen for a device and returns only the
// matching rules whose value differs from the one last observed. A key the
// device has never reported counts as changed, so a first-ever event — a leak,
// a doorbell — still notifies.
func (c *Client) changedRules(deviceID string, state map[string]any, matches []Rule) []Rule {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()

	seen := c.lastState[deviceID]
	if seen == nil {
		seen = make(map[string]string, len(state))
		c.lastState[deviceID] = seen
	}

	var changed []Rule
	for _, rule := range matches {
		current := canonicalValue(state[rule.Key])
		if previous, ok := seen[rule.Key]; !ok || previous != current {
			changed = append(changed, rule)
		}
	}

	for key, value := range state {
		seen[key] = canonicalValue(value)
	}
	return changed
}

// loadLastState seeds the change detector from the persisted device state, so a
// hub restart does not re-notify for whatever was already active — plugins
// re-report their current state on every start.
func loadLastState(store *registry.Store) map[string]map[string]string {
	baseline := map[string]map[string]string{}
	devices, err := store.GetAllDevices()
	if err != nil {
		return baseline
	}
	for _, device := range devices {
		keys := make(map[string]string, len(device.State))
		for key, value := range device.State {
			keys[key] = canonicalValue(value)
		}
		baseline[device.ID] = keys
	}
	return baseline
}

// ForgetDevice drops the change-detection baseline for a device. Call it when a
// device is removed: keeping the baseline would suppress the first alert if a
// device with the same id is later re-added already active, and the map would
// otherwise grow with every device id the hub has ever seen.
func (c *Client) ForgetDevice(deviceID string) {
	c.stateMu.Lock()
	delete(c.lastState, deviceID)
	c.stateMu.Unlock()

	// The cooldown is keyed by device too: a device re-added under the same id
	// must not inherit the silence of the one it replaces.
	c.sentMu.Lock()
	delete(c.lastSent, deviceID)
	c.sentMu.Unlock()
}

// canonicalValue renders a state value as a stable string, tolerating the JSON
// shapes plugins send, so float64(42) and int(42) compare equal.
func canonicalValue(v any) string {
	switch value := v.(type) {
	case nil:
		return "null"
	case bool:
		return strconv.FormatBool(value)
	case float64:
		return strconv.FormatFloat(value, 'f', -1, 64)
	case float32:
		return strconv.FormatFloat(float64(value), 'f', -1, 64)
	case int:
		return strconv.Itoa(value)
	case int64:
		return strconv.FormatInt(value, 10)
	case string:
		return value
	default:
		return fmt.Sprintf("%v", value)
	}
}

// notificationTitle identifies the device that raised the alert. With no device
// name the room is the best identity available; with neither, the hub names
// itself. The room lands in the title or the body, never in both.
func notificationTitle(name, room string) string {
	switch {
	case name != "":
		return name
	case room != "":
		return room
	default:
		return "Doimus"
	}
}

// notificationBody states what changed. The title already answers where, so the
// room is appended only when the device name does not answer it — a device
// called "Kitchen Window" in room "Kitchen" must not print the location twice.
func notificationBody(rule Rule, name, room, lang string) string {
	what := localizedCategoryPush(rule.Key, rule.Value, lang)
	if what == "" {
		what = fmt.Sprintf("%s: %s", rule.Key, rule.Value)
	}
	// An empty name means the room became the title, so it is spoken for either
	// way and repeating it would be the very duplication this avoids.
	if room == "" || name == "" || roomAlreadyNamed(name, room) {
		return what
	}
	return fmt.Sprintf("%s · %s", what, room)
}

// roomAlreadyNamed reports whether the device name already contains the room, so
// the body does not say the same place twice. Whole words only: a room of "Kit"
// must not match the name "Kitchen", or that device would silently lose its
// location.
func roomAlreadyNamed(name, room string) bool {
	return strings.Contains(normalizedWords(name), normalizedWords(room))
}

// normalizedWords lower-cases a name and collapses every run of non-letter,
// non-digit characters into a single space, padding both ends. Comparing two of
// these with strings.Contains then matches on word boundaries for free — the
// padding is what stops "Kitchen" from matching inside "Kitchenette" — and makes
// punctuation and spacing differences ("Kitchen-Door", "kitchen  door")
// irrelevant.
func normalizedWords(s string) string {
	var b strings.Builder
	b.WriteByte(' ')
	space := true
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
			space = false
			continue
		}
		if !space {
			b.WriteByte(' ')
			space = true
		}
	}
	if !space {
		b.WriteByte(' ')
	}
	return b.String()
}

// Prefs returns a copy of the notification preferences.
func (c *Client) Prefs() Preferences {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.cfg.Prefs
}

// EffectiveRules compiles the enabled alert categories and the custom rules into
// the single rule set the matcher evaluates. Mutes are applied separately, in
// HandleStateChange, because they are a veto rather than a rule.
func (c *Client) EffectiveRules() []Rule {
	c.mu.RLock()
	prefs := c.cfg.Prefs
	custom := append([]Rule(nil), c.cfg.Rules...)
	c.mu.RUnlock()

	rules := make([]Rule, 0, len(BuiltinCategories)+len(custom))
	for _, category := range BuiltinCategories {
		if prefs.Categories[category.Key] {
			rules = append(rules, Rule{Key: category.Key, Value: category.Value})
		}
	}
	return append(rules, custom...)
}

// matchingRules returns the rules that fire for this change. Split out from the
// queue so the matching logic is testable without racing the sender goroutine.
func matchingRules(rules []Rule, deviceID string, state map[string]any) []Rule {
	var matched []Rule
	for _, rule := range rules {
		if rule.DeviceID != "" && rule.DeviceID != deviceID {
			continue
		}
		value, ok := state[rule.Key]
		if !ok || !matchValue(value, rule.Value) {
			continue
		}
		matched = append(matched, rule)
	}
	return matched
}

// Rules returns a copy of the configured rules.
func (c *Client) Rules() []Rule {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return append([]Rule(nil), c.cfg.Rules...)
}

// ─── Queue ───────────────────────────────────────────────────────────────────

// pruneRetention bounds the cooldown map: a per-device entry is dropped once
// its last notification is older than any cooldown it could suppress. Without
// it the map grows with every device id the hub has ever seen.
const pruneRetention = 24 * time.Hour

func (c *Client) loop() {
	defer close(c.doneCh)
	prune := time.NewTicker(6 * time.Hour)
	defer prune.Stop()
	for {
		select {
		case <-c.stopCh:
			return
		case <-prune.C:
			c.prune()
		case n := <-c.queue:
			c.deliver(n)
		}
	}
}

// prune drops cooldown bookkeeping for devices that have been quiet past
// pruneRetention. The change-detection baseline is not pruned here: a device
// that has not changed state in days must still suppress a re-report of that
// same state, or a restart-free hub would start notifying for unchanged values.
// The baseline is instead bounded by device lifetime (ForgetDevice on removal),
// which is the only event that can retire it safely.
func (c *Client) prune() {
	cutoff := time.Now().Add(-pruneRetention)

	c.sentMu.Lock()
	defer c.sentMu.Unlock()
	for deviceID, byKey := range c.lastSent {
		for key, at := range byKey {
			if at.Before(cutoff) {
				delete(byKey, key)
			}
		}
		if len(byKey) == 0 {
			delete(c.lastSent, deviceID)
		}
	}
}

func (c *Client) deliver(n Notification) {
	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), requestTimeout)
		lastErr = c.Send(ctx, n)
		cancel()

		if lastErr == nil {
			return
		}
		if attempt < maxAttempts {
			// Back off between attempts; the relay may be briefly unreachable.
			select {
			case <-time.After(time.Duration(attempt) * time.Second):
			case <-c.stopCh:
				return
			}
		}
	}

	c.log.Warn("push relay: notification failed",
		"title", n.Title,
		"error", lastErr,
	)
}

// ─── HTTP ────────────────────────────────────────────────────────────────────

// do performs an unauthenticated relay call (enrollment only). Authenticated
// calls go through doSigned.
func (c *Client) do(ctx context.Context, method, url string, body, out any) error {
	return c.doRequest(ctx, method, url, body, out, nil)
}

// doSigned performs an authenticated relay call: it signs
// "<timestamp>.<method>.<path>.<sha256-hex of body>" with the hub's Ed25519
// private key and sends the signature in headers. The message binds the exact
// body bytes, so a captured request cannot be altered, and the timestamp, so
// it cannot be replayed later. The private key itself never leaves the hub.
func (c *Client) doSigned(ctx context.Context, method, url string, cfg Config, body, out any) error {
	key, ok := cfg.signingKey()
	if !ok {
		return fmt.Errorf("hub has no usable signing key")
	}
	return c.doRequest(ctx, method, url, body, out, func(req *http.Request, rawBody []byte) error {
		timestamp := strconv.FormatInt(time.Now().Unix(), 10)
		path := ""
		if parsed, err := neturl.Parse(url); err == nil {
			path = parsed.Path
		}
		digest := sha256.Sum256(rawBody)
		message := timestamp + "." + method + "." + path + "." + hex.EncodeToString(digest[:])
		signature := ed25519.Sign(key, []byte(message))
		req.Header.Set("X-Hub-Id", cfg.HubID)
		req.Header.Set("X-Timestamp", timestamp)
		req.Header.Set("X-Signature", base64.RawURLEncoding.EncodeToString(signature))
		return nil
	})
}

func (c *Client) doRequest(ctx context.Context, method, url string, body, out any, sign func(*http.Request, []byte) error) error {
	var rawBody []byte
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("encode body: %w", err)
		}
		rawBody = encoded
	}

	var reader io.Reader
	if rawBody != nil {
		reader = bytes.NewReader(rawBody)
	}

	req, err := http.NewRequestWithContext(ctx, method, url, reader)
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if sign != nil {
		if err := sign(req, rawBody); err != nil {
			return err
		}
	}

	resp, err := c.client.Do(req)
	if err != nil {
		return fmt.Errorf("request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// The body carries an error code, never a credential.
		detail, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("relay returned %d: %s", resp.StatusCode, strings.TrimSpace(string(detail)))
	}

	if out != nil {
		if err := json.NewDecoder(io.LimitReader(resp.Body, 64*1024)).Decode(out); err != nil {
			return fmt.Errorf("decode response: %w", err)
		}
	}
	return nil
}

// matchValue compares a state value to a rule's string, tolerating the JSON
// number/bool shapes that arrive from plugins. It reuses the same canonical
// rendering the change detector uses, so a rule and the baseline agree.
func matchValue(state any, want string) bool {
	return canonicalValue(state) == want
}
