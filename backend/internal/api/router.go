package api

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/doimus/backend/config"
	"github.com/doimus/backend/internal/ai"
	"github.com/doimus/backend/internal/automation"
	"github.com/doimus/backend/internal/backup"
	"github.com/doimus/backend/internal/catalog"
	"github.com/doimus/backend/internal/crypto"
	"github.com/doimus/backend/internal/diagnostics"
	"github.com/doimus/backend/internal/mcp"
	"github.com/doimus/backend/internal/plugin"
	"github.com/doimus/backend/internal/pushrelay"
	"github.com/doimus/backend/internal/registry"
	"github.com/gofiber/adaptor/v2"
	"github.com/gofiber/fiber/v2"
	"github.com/gofiber/fiber/v2/middleware/cors"
	"github.com/gofiber/fiber/v2/middleware/limiter"
	"github.com/gofiber/fiber/v2/middleware/logger"
	"github.com/gofiber/fiber/v2/middleware/recover"
	fiberws "github.com/gofiber/websocket/v2"
	"github.com/golang-jwt/jwt/v5"
)

// configMu serializes read-modify-write operations on the config file
// to prevent TOCTOU races from concurrent rotate-pin requests.
var configMu sync.Mutex

// authState holds the revoked-token set for the lifetime of the process.
// Tokens are keyed by their `jti` claim (a UUID added at issuance).
type authState struct {
	mu      sync.RWMutex
	revoked map[string]time.Time // jti → revocation time
}

func newAuthState() *authState {
	s := &authState{revoked: make(map[string]time.Time)}
	go s.periodicCleanup()
	return s
}

func (a *authState) periodicCleanup() {
	ticker := time.NewTicker(10 * time.Minute)
	defer ticker.Stop()
	for range ticker.C {
		a.mu.Lock()
		cutoff := time.Now().Add(-jwtExpiry)
		for k, t := range a.revoked {
			if t.Before(cutoff) {
				delete(a.revoked, k)
			}
		}
		a.mu.Unlock()
	}
}

// pairState holds brute-force protection state for the /pair endpoint.
// SEC-37: Lockout state is persisted to disk so it survives restarts.
type pairState struct {
	mu           sync.Mutex
	attemptCount int
	strikes      int
	lockedUntil  time.Time
	persistPath  string
}

// pairAttemptsPerBurst is how many wrong PINs are tolerated before the state
// escalates to the next strike.
const pairAttemptsPerBurst = 5

// pairLockoutLadder is the lockout applied to each consecutive failed burst.
// A fixed lockout bounds an attacker to a constant guess rate forever, so the
// penalty grows: 5 wrong PINs buy 5 minutes, then 15, then an hour, and an hour
// for every burst after that. Someone who mistypes once or twice never sees past
// the first step, and a successful pairing clears the ladder.
var pairLockoutLadder = []time.Duration{5 * time.Minute, 15 * time.Minute, time.Hour}

// pairLockout returns the lockout for the given strike count (1-based).
func pairLockout(strikes int) time.Duration {
	if strikes < 1 {
		strikes = 1
	}
	if strikes > len(pairLockoutLadder) {
		strikes = len(pairLockoutLadder)
	}
	return pairLockoutLadder[strikes-1]
}

func newPairState(persistPath string) *pairState {
	ps := &pairState{persistPath: persistPath}
	ps.load()
	return ps
}

// pairStateData is the on-disk representation of the pair lockout.
type pairStateData struct {
	AttemptCount int       `json:"attempt_count"`
	Strikes      int       `json:"strikes"`
	LockedUntil  time.Time `json:"locked_until"`
}

func (ps *pairState) load() {
	data, err := os.ReadFile(ps.persistPath)
	if err != nil || len(data) == 0 {
		return
	}
	var state pairStateData
	if err := json.Unmarshal(data, &state); err != nil {
		return
	}
	ps.attemptCount = state.AttemptCount
	ps.strikes = state.Strikes
	ps.lockedUntil = state.LockedUntil
}

func (ps *pairState) persist() {
	data, err := json.Marshal(pairStateData{
		AttemptCount: ps.attemptCount,
		Strikes:      ps.strikes,
		LockedUntil:  ps.lockedUntil,
	})
	if err != nil {
		return
	}
	os.WriteFile(ps.persistPath, data, 0600)
}

// pinHolder holds the current server PIN hash and allows atomic in-memory rotation.
type pinHolder struct {
	mu      sync.RWMutex
	pinHash string
}

func newPinHolder(pinHash string) *pinHolder {
	return &pinHolder{pinHash: pinHash}
}

func (p *pinHolder) get() string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.pinHash
}

func (p *pinHolder) set(hash string) {
	p.mu.Lock()
	p.pinHash = hash
	p.mu.Unlock()
}

func (a *authState) revoke(jti string) {
	a.mu.Lock()
	a.revoked[jti] = time.Now()
	if len(a.revoked) > cleanupLimit {
		cutoff := time.Now().Add(-jwtExpiry)
		for k, t := range a.revoked {
			if t.Before(cutoff) {
				delete(a.revoked, k)
			}
		}
	}
	a.mu.Unlock()
}

func (a *authState) revokeAt(jti string, t time.Time) {
	a.mu.Lock()
	a.revoked[jti] = t
	a.mu.Unlock()
}

func (a *authState) isRevoked(jti string) bool {
	a.mu.RLock()
	_, ok := a.revoked[jti]
	a.mu.RUnlock()
	return ok
}

// LastCpuPercent stores the most recent CPU percentage (0-100) as a float64.
// Updated by the system_stats broadcast goroutine; read by systemInfoHandler.
var LastCpuPercent atomic.Uint64 // stores cpu% × 100 as uint64 for lock-free access

// RestartCh signals the main goroutine to perform a graceful restart.
var RestartCh = make(chan struct{}, 1)

// PoweroffCh signals the main goroutine to shut down gracefully and then ask
// the host to power the board off (see requestBoardPoweroff in cmd/doimus).
var PoweroffCh = make(chan struct{}, 1)

// Version is the Doimus backend version. Overridden via ldflags during release builds.
// Default: 0.0.0-dev for local development.
var Version = "0.4.4"

const (
	jwtExpiry    = 30 * 24 * time.Hour
	cleanupLimit = 1000 // clean up stale entries after this many revocations
)

// apiResponse is the standard JSON envelope.
type apiResponse struct {
	Data  any     `json:"data"`
	Error *string `json:"error"`
}

// SetupRoutes wires all routes onto the Fiber app.
func SetupRoutes(
	app *fiber.App,
	reg *registry.Registry,
	eng *automation.Engine,
	mgr *plugin.Manager,
	relay *pushrelay.Client,
	hub *Hub,
	catalogRaw []byte, // kept for backward compat; used as fallback
	jwtSecret string,
	serverPin string,
	startTime time.Time,
	log *slog.Logger,
	store *registry.Store,
	dataDir string, // SEC-37: directory for persisting pair lockout state
	oauthRefresher *registry.OAuthRefresher,
	aiEngine *ai.Engine,
	mcpSvc *mcp.Service,
	backupSvc *backup.Service,
) {
	auth := newAuthState()
	pair := newPairState(filepath.Join(dataDir, "pair_state.txt"))
	pin := newPinHolder(serverPin)

	// Load persisted revoked JTIs on startup.
	if store != nil {
		if jtis, err := store.GetRevokedJTIs(); err == nil {
			now := time.Now()
			for _, jti := range jtis {
				auth.revokeAt(jti, now)
			}
		}
	}

	// Global middleware
	app.Use(recover.New())
	app.Use(logger.New(logger.Config{
		Next: func(c *fiber.Ctx) bool {
			return c.Path() == "/api/v1/system/health"
		},
	}))
	app.Use(securityHeadersMiddleware())
	app.Use(requireJSONContent())
	// Global request rate limit (per client IP): defense-in-depth against abuse.
	// The /pair endpoint applies a stricter limiter below.
	app.Use(limiter.New(limiter.Config{
		Max:        600,
		Expiration: time.Minute,
	}))
	// Only backup restore legitimately carries a large body (plugin sources up
	// to the app's 200 MB limit). Every other endpoint is small JSON/form data;
	// a tight cap keeps a misbehaving client from pushing the hub into memory
	// pressure on a small board.
	app.Use(limitNonRestoreBody)
	app.Use(cors.New(cors.Config{
		AllowOriginsFunc: func(origin string) bool {
			return isAllowedOrigin(origin)
		},
		AllowHeaders: "Origin, Content-Type, Accept, Authorization",
		AllowMethods: "GET, POST, PUT, PATCH, DELETE",
	}))

	// WebSocket upgrade middleware
	app.Use("/ws", func(c *fiber.Ctx) error {
		if fiberws.IsWebSocketUpgrade(c) {
			// SEC-05: Prefer Authorization header over query parameter to prevent token leakage in logs.
			token := extractWebSocketToken(c)
			if _, reason := validateJWTWithReason(token, jwtSecret, auth); reason != "" {
				log.Warn("ws upgrade rejected",
					"remote", c.IP(),
					"token_present", token != "",
					"reason", reason,
				)
				msg := "unauthorized"
				return c.Status(fiber.StatusUnauthorized).JSON(apiResponse{Error: &msg})
			}
			c.Locals("allowed", true)
			return c.Next()
		}
		return fiber.ErrUpgradeRequired
	})
	app.Get("/ws", WSHandler(hub, reg, eng, mgr, store, log, startTime, dataDir))

	// OAuth state for CSRF protection
	oAuthState := newOAuthState()
	// Short-lived tokens for the hub-served plugin setup page.
	setupTokenStore := newSetupTokens()

	// Metrics endpoint (Prometheus-compatible). JWT-protected: it exposes
	// device/plugin counts and runtime gauges that should not be public.
	app.Get("/metrics", jwtMiddleware(jwtSecret, auth), metricsHandlerFunc(reg, eng, mgr, startTime))

	// Public endpoints (no JWT required)
	app.Get("/api/v1/system/health", healthHandler(mgr))
	// First-run only: the pairing PIN, so the app can show it to a first-time
	// user during Wi-Fi setup (see setupPinHandler). Permanently closed by the
	// first successful pairing.
	app.Get("/api/v1/setup/pin", setupPinHandler(store, log))
	app.Post("/api/v1/system/pair",
		limiter.New(limiter.Config{Max: 10, Expiration: time.Minute}),
		pairHandler(pin, jwtSecret, pair, store, log),
	)
	// Refresh is public by design: it recovers from an *expired* access token, so
	// it cannot require one. Must be registered before the v1 group below, whose
	// prefix middleware would otherwise apply JWT auth to it.
	app.Post("/api/v1/auth/refresh",
		limiter.New(limiter.Config{Max: 30, Expiration: time.Minute}),
		refreshHandler(jwtSecret, auth, store, log),
	)
	// OAuth callback — IdP redirects here, no JWT possible
	if store != nil {
		app.Get("/api/v1/auth/callback", oauthCallbackHandler(oAuthState, mgr, store, log))
	}
	// Plugin setup page — opened by the system browser from the app, so it
	// carries a short-lived token in the path instead of a JWT. The entry page
	// resolves a 6-digit code, so it gets its own per-IP limiter on top of the
	// global one.
	app.Get("/setup",
		limiter.New(limiter.Config{Max: 10, Expiration: time.Minute}),
		setupEntryHandler(setupTokenStore),
	)
	app.Get("/api/v1/auth/setup/:token", setupPageHandler(setupTokenStore, mgr, log))
	app.Get("/api/v1/auth/setup/:token/qr.png", setupQRHandler(setupTokenStore, mgr, log))
	app.Post("/api/v1/auth/setup/:token/action", setupActionHandler(setupTokenStore, mgr, log))

	// Plugin-hosted web UIs, proxied on the hub's own port. The plugin's own
	// page/session cookie handles authentication; no extra port is published.
	registerPluginWebRoutes(app, mgr, log)

	// Public media endpoints — accept JWT via Authorization header OR token query parameter
	// because image loads from Coil (mobile) can't set custom headers.
	// These MUST be registered BEFORE the v1 group because Fiber's Group() creates a prefix
	// middleware that catches all /api/v1/* requests (including routes registered on app directly).
	plh := &pluginsHandler{manager: mgr, catalog: catalog.NewFetcher(catalogRaw), hub: hub, store: store, reg: reg, log: log}
	mediaAuth := mediaJWTMiddleware(jwtSecret, auth, log)
	app.Get("/api/v1/plugins/:id/mjpeg/:camera/snapshot", mediaAuth, plh.mjpegSnapshot)
	app.Get("/api/v1/plugins/:id/mjpeg/:camera", mediaAuth, plh.mjpegStream)
	app.Get("/api/v1/plugins/:id/image/:device/:key", mediaAuth, plh.deviceImage)
	app.Get("/api/v1/plugins/:id/images/:device", mediaAuth, plh.listDeviceImages)
	app.Get("/api/v1/plugins/:id/images/:device/:index", mediaAuth, plh.getDeviceImageHistory)
	app.Delete("/api/v1/plugins/:id/images/:device", mediaAuth, plh.deleteDeviceImages)

	// MCP endpoint for agents. Registered before the JWT group because it has
	// its own credential: agents authenticate with the dedicated MCP token
	// (read/control tools only) instead of the app's admin JWT, so a leaked
	// agent token cannot install plugins, restore backups or rotate the PIN.
	// An admin JWT is still accepted, and while MCP is off the path answers 404.
	if mcpSvc != nil {
		mcpEndpoint := adaptor.HTTPHandlerFunc(mcpSvc.Handler().ServeHTTP)
		mcpAuth := func(c *fiber.Ctx) error {
			if !mcpSvc.Enabled() {
				return fiber.ErrNotFound
			}
			token := bearerToken(c)
			if mcpSvc.TokenMatches(token) || validateJWT(token, jwtSecret, auth) {
				return c.Next()
			}
			msg := "unauthorized"
			return c.Status(fiber.StatusUnauthorized).JSON(apiResponse{Error: &msg})
		}
		mcpHandlerFunc := func(c *fiber.Ctx) error { return mcpEndpoint(c) }
		app.All("/api/v1/mcp", mcpAuth, mcpHandlerFunc)
		app.All("/api/v1/mcp/*", mcpAuth, mcpHandlerFunc)
	}

	// Protected routes — group prefix middleware applies JWT to all /api/v1/* routes
	v1 := app.Group("/api/v1", jwtMiddleware(jwtSecret, auth))

	// Auth (refresh is registered above, before the JWT group)
	v1.Post("/auth/revoke", revokeHandler(jwtSecret, auth, store, log))
	// OAuth routes
	if store != nil {
		v1.Get("/auth/authorize-url", authorizeURLHandler(oAuthState, setupTokenStore, mgr, log))
		v1.Post("/auth/oauth/exchange", oauthExchangeHandler(oAuthState, mgr, store, log))
		v1.Get("/auth/oauth/status/:pluginId", getOAuthStatusHandler(mgr, store))
		v1.Post("/auth/oauth/refresh/:pluginId", refreshOAuthTokensHandler(oauthRefresher, mgr, store, log))
	}

	// Capability vocabulary shared by clients and automations.
	v1.Get("/capabilities", capabilitiesHandler)

	// System
	v1.Get("/system/info", systemInfoHandler(store, reg, mgr, eng, startTime, dataDir))
	v1.Get("/system/diagnostics", diagnosticsHandler(store, reg, mgr))
	v1.Post("/system/restart", restartHandler(log))
	v1.Post("/system/poweroff", poweroffHandler(log))
	v1.Get("/system/ssh", getSSHHandler(log))
	v1.Post("/system/ssh", setSSHHandler(log))
	v1.Get("/system/pin", getPairingPinHandler(log))
	v1.Post("/system/rotate-pin", rotatePinHandler(pin, log))

	// System config — encrypted weather API key storage
	if store != nil {
		v1.Get("/system/config/weather", getWeatherConfigHandler(store))
		v1.Put("/system/config/weather", setWeatherConfigHandler(store, log))
		v1.Get("/system/config/energy", getEnergyConfigHandler(store))
		v1.Put("/system/config/energy", setEnergyConfigHandler(store, log))
	}

	// MCP configuration (admin-only). The MCP endpoint itself is registered
	// above, outside the JWT group, because it accepts its own scoped token.
	if mcpSvc != nil {
		mh := &mcpHandler{svc: mcpSvc, log: log}
		v1.Get("/system/config/mcp", mh.getMcpConfig)
		v1.Put("/system/config/mcp", mh.setMcpConfig)
	}

	// System backup & restore, and the update check.
	if store != nil {
		bh := &systemBackupHandler{store: store, dataDir: dataDir, installDir: mgr.InstallDir(), log: log}
		v1.Get("/system/backup", bh.download)
		v1.Post("/system/restore", bh.restore)
		if backupSvc != nil {
			sh := &systemBackupScheduleHandler{svc: backupSvc, log: log}
			v1.Get("/system/backup/schedule", sh.get)
			v1.Put("/system/backup/schedule", sh.put)
			v1.Post("/system/backup/schedule/run", sh.run)
			v1.Post("/system/backup/schedule/test", sh.test)
		}
	}
	uh := newSystemUpdateHandler(log, nil)
	v1.Get("/system/update/check", uh.check)
	v1.Post("/system/update/apply", uh.apply)

	// Devices
	dh := &devicesHandler{reg: reg, hub: hub, engine: eng, mgr: mgr, log: log}
	if store != nil {
		dh.cs = store
	}
	v1.Get("/devices", dh.listDevices)
	v1.Post("/devices/bulk-set", dh.setDevicesState)
	v1.Get("/devices/:id", dh.getDevice)
	v1.Get("/devices/:id/timeline", dh.getDeviceTimeline)
	v1.Get("/devices/:id/samples", dh.getDeviceSamples)
	v1.Get("/devices/:id/samples.csv", dh.getDeviceSamplesCSV)
	v1.Get("/devices/:id/rollups", dh.getDeviceRollups)
	v1.Get("/devices/:id/energy/monthly", dh.getDeviceMonthlyEnergy)
	v1.Get("/devices/:id/energy/daily", dh.getDeviceDailyEnergy)
	v1.Get("/devices/:id/usage/daily", dh.getDeviceUsageDaily)
	v1.Get("/devices/:id/usage/monthly", dh.getDeviceUsageMonthly)
	v1.Get("/devices/:id/usage/periods", dh.listDeviceUsagePeriods)
	v1.Post("/devices/:id/usage/periods", dh.upsertDeviceUsagePeriod)
	v1.Get("/energy/overview", energyOverviewHandler(store, reg, log))
	v1.Post("/devices/:id/set", dh.setDeviceState)
	v1.Patch("/devices/:id", dh.updateDeviceMeta)
	v1.Patch("/devices/:id/metadata", dh.updateDeviceMetadata)
	v1.Delete("/devices/:id", dh.deleteDevice)
	v1.Delete("/devices/:id/activity", dh.wipeDeviceActivity)
	v1.Delete("/activity", dh.wipeAllActivity)

	// Rooms
	v1.Get("/rooms", dh.listRooms)
	v1.Post("/rooms", dh.createRoom)
	v1.Patch("/rooms/:name", dh.renameRoom)
	v1.Delete("/rooms/:name", dh.deleteRoom)
	v1.Post("/rooms/:name/set", dh.setRoomState)

	// Plugins (plh already defined above for media routes)
	v1.Get("/plugins", plh.listPlugins)
	v1.Post("/plugins/install", plh.installPlugin)
	v1.Get("/plugins/catalog", plh.getCatalog)
	v1.Get("/plugins/updates", plh.checkPluginUpdates)
	v1.Get("/plugins/:id/config-schema", plh.getPluginConfigSchema)
	v1.Get("/plugins/:id/activity", plh.getPluginActivity)
	v1.Put("/plugins/:id/update", plh.updatePlugin)
	v1.Patch("/plugins/:id/config", plh.updatePluginConfig)
	v1.Post("/plugins/:id/config/test", plh.testPluginConfig)
	v1.Delete("/plugins/:id", plh.deletePlugin)
	v1.Post("/plugins/:id/restart", plh.restartPlugin)
	v1.Post("/plugins/:id/rollback", plh.rollbackPlugin)
	v1.Post("/plugins/:id/enable", plh.enablePlugin)
	v1.Post("/plugins/:id/disable", plh.disablePlugin)
	v1.Get("/plugins/:id/health", plh.getPluginHealth)
	v1.Get("/plugins/:id/logs", plh.getPluginLogs)
	v1.Post("/plugins/:id/action", plh.pluginAction)
	// Push — a built-in hub service rather than a plugin, since the relay
	// credential is a secret that belongs in the encrypted store.
	ph := &pushHandler{relay: relay, engine: eng, pluginAction: mgr.ConsumePushAction, log: log}
	v1.Get("/push/config", ph.getPushConfig)
	v1.Put("/push/config", ph.setPushConfig)
	v1.Post("/push/token", ph.registerPushToken)
	v1.Post("/push/unregister", ph.unregisterPushToken)
	v1.Post("/push/send", ph.sendPush)
	v1.Post("/push/action", ph.runPushAction)

	// Automations
	ah := &automationsHandler{engine: eng, reg: reg, hub: hub, log: log}
	v1.Get("/automations/templates", listAutomationTemplates)
	v1.Get("/automations", ah.listAutomations)
	v1.Post("/automations", ah.createAutomation)
	v1.Put("/automations/:id", ah.updateAutomation)
	v1.Delete("/automations/:id", ah.deleteAutomation)
	v1.Patch("/automations/:id/toggle", ah.toggleAutomation)
	v1.Post("/automations/:id/trigger", ah.triggerAutomation)
	if store != nil {
		v1.Get("/automations/:id/logs", func(c *fiber.Ctx) error {
			return getAutomationLogs(store, c)
		})
	}

	// AI — built-in offline voice/command engine (Needle 3). Non-fatal: if the
	// model is not loaded, the endpoints return a readiness error instead of panicking.
	if aiEngine != nil {
		aih := newAIHandler(aiEngine, reg, hub, mgr, log)
		v1.Post("/ai/command", aih.HandleCommand)
		v1.Post("/ai/confirm", aih.HandleConfirm)
		v1.Get("/ai/status", aih.HandleStatus)
		v1.Get("/ai/config", aih.HandleGetConfig)
		v1.Put("/ai/config", aih.HandleSetConfig)
	}
}

// ─── JWT middleware ───────────────────────────────────────────────────────────

// mediaJWTMiddleware validates JWT from either the Authorization header (Bearer token)
// or the "token" query parameter. Used for media endpoints (MJPEG snapshots, device images)
// where image-loading libraries like Coil cannot set custom HTTP headers.
func mediaJWTMiddleware(secret string, auth *authState, log *slog.Logger) fiber.Handler {
	return func(c *fiber.Ctx) error {
		tokenStr := c.Query("token")
		authSource := "query"
		if tokenStr == "" {
			header := c.Get(fiber.HeaderAuthorization)
			if len(header) >= 8 && header[:7] == "Bearer " {
				tokenStr = header[7:]
				authSource = "header"
			} else {
				authSource = "none"
			}
		}
		log.Debug("media auth",
			"path", c.Path(),
			"source", authSource,
			"token_len", len(tokenStr),
			"valid", validateJWT(tokenStr, secret, auth),
		)
		if !validateJWT(tokenStr, secret, auth) {
			msg := "unauthorized"
			return c.Status(fiber.StatusUnauthorized).JSON(apiResponse{Error: &msg})
		}
		c.Locals("tokenStr", tokenStr)
		return c.Next()
	}
}

// jwtScopeAdmin is the scope carried by a paired app's token: full access.
// Tokens minted for narrower interfaces (such as MCP) carry a different scope
// and are rejected by the admin middleware.
const jwtScopeAdmin = "admin"

// maxDefaultBodyBytes caps every request body except backup restore, which
// legitimately uploads archives up to the Fiber app's 200 MB limit.
const maxDefaultBodyBytes = 4 << 20

func limitNonRestoreBody(c *fiber.Ctx) error {
	if c.Path() == "/api/v1/system/restore" {
		return c.Next()
	}
	if c.Request().Header.ContentLength() > maxDefaultBodyBytes {
		msg := "request body too large"
		return c.Status(fiber.StatusRequestEntityTooLarge).JSON(apiResponse{Error: &msg})
	}
	return c.Next()
}

// bearerToken extracts a Bearer credential from the Authorization header.
func bearerToken(c *fiber.Ctx) string {
	header := c.Get(fiber.HeaderAuthorization)
	if len(header) < 8 || !strings.EqualFold(header[:7], "Bearer ") {
		return ""
	}
	return strings.TrimSpace(header[7:])
}

func jwtMiddleware(secret string, auth *authState) fiber.Handler {
	return func(c *fiber.Ctx) error {
		tokenStr := bearerToken(c)
		if tokenStr == "" {
			msg := "missing or invalid Authorization header"
			return c.Status(fiber.StatusUnauthorized).JSON(apiResponse{Error: &msg})
		}
		claims, reason := validateJWTWithReason(tokenStr, secret, auth)
		if reason != "" {
			msg := "invalid token"
			return c.Status(fiber.StatusUnauthorized).JSON(apiResponse{Error: &msg})
		}
		if scope, _ := claims["scope"].(string); scope != "" && scope != jwtScopeAdmin {
			msg := "insufficient scope"
			return c.Status(fiber.StatusForbidden).JSON(apiResponse{Error: &msg})
		}
		// Store token string in Locals so the revoke handler can extract the jti.
		c.Locals("tokenStr", tokenStr)
		return c.Next()
	}
}

func validateJWT(tokenStr, secret string, auth *authState) bool {
	_, reason := validateJWTWithReason(tokenStr, secret, auth)
	return reason == ""
}

// validateJWTWithReason validates the JWT and returns a human-readable reason
// on failure ("" on success). Used by the WS middleware to log *why* the token
// was rejected so the user can distinguish stale-secrets from expiry from revocation.
func validateJWTWithReason(tokenStr, secret string, auth *authState) (claims jwt.MapClaims, reason string) {
	claims, jti, err := parseJWT(tokenStr, secret)
	if err != nil {
		// Surface the underlying error so we can tell "signature invalid"
		// (volume wiped / secret regenerated) from "token expired".
		return nil, err.Error()
	}
	if auth.isRevoked(jti) {
		if legacy, _ := claims["jti"].(string); legacy == "" {
			// Legacy tokens without jti: the revocation key is a hash.
			return claims, "revoked (legacy)"
		}
		return claims, "revoked jti"
	}
	return claims, ""
}

// extractTokenStr retrieves the JWT string from the request, preferring
// the middleware-stored value (c.Locals("tokenStr")) over re-parsing the header.
func extractTokenStr(c *fiber.Ctx) string {
	tokenStr, _ := c.Locals("tokenStr").(string)
	if tokenStr != "" {
		return tokenStr
	}
	header := c.Get(fiber.HeaderAuthorization)
	if len(header) >= 8 {
		return header[7:]
	}
	return ""
}

// parseJWT parses and validates a JWT against the hub secret. It returns the
// token's claims and its revocation key: the jti claim, or — for legacy tokens
// minted before jti existed — the SHA-256 of the token string.
func parseJWT(tokenStr, secret string) (jwt.MapClaims, string, error) {
	if tokenStr == "" {
		return nil, "", fmt.Errorf("missing token")
	}
	token, err := jwt.Parse(tokenStr, func(t *jwt.Token) (any, error) {
		if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("unexpected signing method: %v", t.Header["alg"])
		}
		return []byte(secret), nil
	})
	if err != nil {
		return nil, "", err
	}
	if !token.Valid {
		return nil, "", fmt.Errorf("invalid token")
	}
	claims, ok := token.Claims.(jwt.MapClaims)
	if !ok {
		return nil, "", fmt.Errorf("unexpected claims type")
	}
	// Derive revocation key: prefer jti claim, fall back to SHA-256 of full token.
	jti, _ := claims["jti"].(string)
	if jti == "" {
		hash := sha256.Sum256([]byte(tokenStr))
		jti = hex.EncodeToString(hash[:])
	}
	return claims, jti, nil
}

// parseTokenClaims parses and validates the JWT from the request and extracts
// its claims plus the revocation key (jti or SHA-256 fallback).
// Returns (claims, jti, tokenStr) on success.
func parseTokenClaims(c *fiber.Ctx, secret string) (jwt.MapClaims, string, string, error) {
	tokenStr := extractTokenStr(c)
	if tokenStr == "" {
		return nil, "", "", fmt.Errorf("missing token")
	}
	claims, jti, err := parseJWT(tokenStr, secret)
	if err != nil {
		return nil, "", "", fmt.Errorf("invalid token: %w", err)
	}
	return claims, jti, tokenStr, nil
}

// revokeHandler marks the caller's token as revoked. A refresh token supplied in
// the body is dropped as well, so "disconnect" genuinely ends the session.
// POST /api/v1/auth/revoke
func revokeHandler(secret string, auth *authState, store *registry.Store, log *slog.Logger) fiber.Handler {
	return func(c *fiber.Ctx) error {
		_, jti, _, err := parseTokenClaims(c, secret)
		if err != nil {
			return badRequest(c, err.Error())
		}
		auth.revoke(jti)
		if store != nil {
			if err := store.RevokeToken(jti, time.Now()); err != nil {
				return serverError(c, log, fmt.Errorf("failed to persist token revocation: %w", err))
			}
		}

		var body struct {
			RefreshToken string `json:"refresh_token"`
		}
		if err := c.BodyParser(&body); err == nil && body.RefreshToken != "" && store != nil {
			if err := store.DeleteRefreshToken(hashRefreshToken(body.RefreshToken)); err != nil {
				return serverError(c, log, fmt.Errorf("failed to revoke refresh token: %w", err))
			}
		}

		return ok(c, fiber.Map{"revoked": true})
	}
}

// refreshHandler exchanges a long-lived refresh token for a new access token.
// The refresh token is single-use: each redemption rotates it.
//
// This endpoint is deliberately PUBLIC. It exists so an *expired* access token
// can be recovered, which means it cannot itself sit behind the JWT middleware —
// doing so made every access-token expiry a forced re-pair.
//
// POST /api/v1/auth/refresh
func refreshHandler(secret string, auth *authState, store *registry.Store, log *slog.Logger) fiber.Handler {
	return func(c *fiber.Ctx) error {
		var body struct {
			RefreshToken string `json:"refresh_token"`
		}
		_ = c.BodyParser(&body)

		if body.RefreshToken != "" {
			return refreshWithRefreshToken(c, secret, store, log, body.RefreshToken)
		}

		// Backward compatibility: clients that predate refresh tokens refresh
		// using their access token as a Bearer credential while it is still valid.
		_, jti, _, err := parseTokenClaims(c, secret)
		if err != nil {
			msg := "missing refresh token"
			return c.Status(fiber.StatusUnauthorized).JSON(apiResponse{Error: &msg})
		}
		if jti != "" {
			auth.revoke(jti)
			if store != nil {
				_ = store.RevokeToken(jti, time.Now())
			}
		}
		newTokenStr, err := issueJWT(secret)
		if err != nil {
			return serverError(c, log, err)
		}
		return ok(c, fiber.Map{"token": newTokenStr})
	}
}

// refreshWithRefreshToken validates a presented refresh token, rotates it and
// issues a fresh access token.
func refreshWithRefreshToken(c *fiber.Ctx, secret string, store *registry.Store, log *slog.Logger, presented string) error {
	unauthorized := func(msg string) error {
		return c.Status(fiber.StatusUnauthorized).JSON(apiResponse{Error: &msg})
	}
	if store == nil {
		return unauthorized("refresh tokens unavailable")
	}

	hash := hashRefreshToken(presented)
	expiresAt, found, err := store.GetRefreshToken(hash)
	if err != nil {
		return serverError(c, log, err)
	}
	if !found {
		return unauthorized("invalid refresh token")
	}
	if time.Now().After(expiresAt) {
		_ = store.DeleteRefreshToken(hash)
		return unauthorized("refresh token expired")
	}

	// Single use: drop the presented token before issuing its replacement.
	if err := store.DeleteRefreshToken(hash); err != nil {
		return serverError(c, log, err)
	}

	newRefresh, newHash, err := newRefreshToken()
	if err != nil {
		return serverError(c, log, err)
	}
	if err := store.SaveRefreshToken(newHash, time.Now().Add(refreshTokenTTL)); err != nil {
		return serverError(c, log, err)
	}

	tokenStr, err := issueJWT(secret)
	if err != nil {
		return serverError(c, log, err)
	}
	return ok(c, fiber.Map{"token": tokenStr, "refresh_token": newRefresh})
}

// ─── System handlers ─────────────────────────────────────────────────────────

// healthHandler answers the liveness probe. It always returns 200 with
// status "ok" so the Docker healthcheck and board supervisor do not restart
// the container over a plugin fault; plugin error/installing counts are
// included for monitors that want to see degradation.
func healthHandler(mgr *plugin.Manager) fiber.Handler {
	return func(c *fiber.Ctx) error {
		data := fiber.Map{"status": "ok"}
		if mgr != nil {
			errCount, installing := 0, 0
			for _, p := range mgr.GetAll() {
				switch p.Status {
				case "error":
					errCount++
				case "installing":
					installing++
				}
			}
			data["plugins_error"] = errCount
			data["plugins_installing"] = installing
		}
		return c.JSON(apiResponse{Data: data})
	}
}

func pairHandler(ph *pinHolder, secret string, ps *pairState, store *registry.Store, log *slog.Logger) fiber.Handler {
	return func(c *fiber.Ctx) error {
		ps.mu.Lock()
		if time.Now().Before(ps.lockedUntil) {
			ps.mu.Unlock()
			msg := "too many attempts, try again later"
			return c.Status(fiber.StatusTooManyRequests).JSON(apiResponse{Error: &msg})
		}

		var body struct {
			Pin string `json:"pin"`
		}
		if err := c.BodyParser(&body); err != nil {
			ps.mu.Unlock()
			return badRequest(c, "invalid request body")
		}

		if !config.VerifyPIN(body.Pin, ph.get()) {
			ps.attemptCount++
			if ps.attemptCount >= pairAttemptsPerBurst {
				ps.strikes++
				ps.lockedUntil = time.Now().Add(pairLockout(ps.strikes))
				ps.attemptCount = 0
			}
			ps.persist()
			ps.mu.Unlock()
			msg := "invalid PIN"
			return c.Status(fiber.StatusUnauthorized).JSON(apiResponse{Error: &msg})
		}

		// SC-P1-08: Clear lockout state on successful pairing. A correct PIN
		// also clears the escalation ladder, so a legitimate user who mistyped
		// is not left on a long lockout.
		ps.attemptCount = 0
		ps.strikes = 0
		ps.lockedUntil = time.Time{}
		ps.persist()
		ps.mu.Unlock()

		tokenStr, err := issueJWT(secret)
		if err != nil {
			return serverError(c, log, err)
		}

		resp := fiber.Map{"token": tokenStr}

		// Issue a long-lived refresh token so the session survives access-token
		// expiry without the user having to re-pair with the PIN.
		if store != nil {
			refreshPlain, refreshHash, err := newRefreshToken()
			if err != nil {
				return serverError(c, log, fmt.Errorf("generate refresh token: %w", err))
			}
			if err := store.SaveRefreshToken(refreshHash, time.Now().Add(refreshTokenTTL)); err != nil {
				return serverError(c, log, fmt.Errorf("store refresh token: %w", err))
			}
			resp["refresh_token"] = refreshPlain
		}

		// Close the first-run claim window: once a phone has paired, the PIN is
		// no longer served unauthenticated by GET /api/v1/setup/pin.
		if store != nil {
			if err := store.SetEncryptedConfig(registry.HubConfigKeyPaired, time.Now().UTC().Format(time.RFC3339)); err != nil {
				log.Warn("could not record the paired state", "error", err)
			}
		}

		return ok(c, resp)
	}
}

// jwtClaims adds the hub's scope claim to the registered JWT claims.
type jwtClaims struct {
	jwt.RegisteredClaims
	Scope string `json:"scope,omitempty"`
}

func issueJWT(secret string) (string, error) {
	return issueJWTWithScope(secret, jwtScopeAdmin)
}

func issueJWTWithScope(secret, scope string) (string, error) {
	claims := jwtClaims{
		RegisteredClaims: jwt.RegisteredClaims{
			ID:        crypto.RandomID(), // jti — used for revocation
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(jwtExpiry)),
			IssuedAt:  jwt.NewNumericDate(time.Now()),
			Issuer:    "doimus",
		},
		Scope: scope,
	}
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	return token.SignedString([]byte(secret))
}

// systemSnapshot reports the live hub figures shared by the system info
// endpoint and the WebSocket sync event: memory, CPU load, disk usage and the
// health summary derived from the plugin manager and diagnostics report.
func systemSnapshot(store *registry.Store, reg *registry.Registry, mgr *plugin.Manager, startTime time.Time, dataDir string) fiber.Map {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	memMB := float64(ms.Alloc) / 1024 / 1024
	cpuPercent := float64(LastCpuPercent.Load()) / 100

	disk := DiskUsage(dataDir)
	issues := diagnosticsHealthIssues(diagnostics.Run(store, reg, mgr))
	if disk.TotalMB > 0 && disk.UsedPercent() >= 90 {
		issues = append(issues, "Low disk space")
	}
	healthStatus, healthIssues := buildHealthSummary(mgr, memMB, cpuPercent, issues...)

	return fiber.Map{
		"version":        Version,
		"uptime_seconds": int(time.Since(startTime).Seconds()),
		"rss_mb":         RssMb(),
		"memory_mb":      memMB,
		"cpu_percent":    cpuPercent,
		"disk_total_mb":  disk.TotalMB,
		"disk_used_mb":   disk.UsedMB,
		"disk_free_mb":   disk.FreeMB,
		"health_status":  healthStatus,
		"health_issues":  healthIssues,
	}
}

func systemInfoHandler(store *registry.Store, reg *registry.Registry, mgr *plugin.Manager, eng *automation.Engine, startTime time.Time, dataDir string) fiber.Handler {
	return func(c *fiber.Ctx) error {
		info := systemSnapshot(store, reg, mgr, startTime, dataDir)
		tzName := ""
		if eng != nil {
			tzName = eng.TimezoneName()
		}
		info["cpu_cores"] = runtime.NumCPU()
		info["device_count"] = len(reg.GetAll())
		info["plugin_count"] = len(mgr.GetAll())
		info["timezone"] = tzName
		return ok(c, info)
	}
}

func buildHealthSummary(mgr *plugin.Manager, memMB float64, cpuPercent float64, extraIssues ...string) (string, []string) {
	issues := make([]string, 0, 4+len(extraIssues))
	pluginErrorCount := 0
	pluginInstallingCount := 0

	if mgr != nil {
		for _, p := range mgr.GetAll() {
			switch p.Status {
			case "error":
				pluginErrorCount++
			case "installing":
				pluginInstallingCount++
			}
		}
	}

	if pluginErrorCount > 0 {
		if pluginErrorCount == 1 {
			issues = append(issues, "1 plugin error")
		} else {
			issues = append(issues, fmt.Sprintf("%d plugin errors", pluginErrorCount))
		}
	}
	if pluginInstallingCount > 0 {
		if pluginInstallingCount == 1 {
			issues = append(issues, "1 plugin installing")
		} else {
			issues = append(issues, fmt.Sprintf("%d plugins installing", pluginInstallingCount))
		}
	}
	issues = append(issues, extraIssues...)
	if memMB > 400 {
		issues = append(issues, "High memory usage")
	}
	if cpuPercent > 80 {
		issues = append(issues, "High CPU usage")
	}

	switch {
	case pluginErrorCount > 0 || memMB > 450 || cpuPercent > 90:
		return "critical", issues
	case len(issues) > 0:
		return "warning", issues
	default:
		return "healthy", issues
	}
}

func restartHandler(log *slog.Logger) fiber.Handler {
	return func(c *fiber.Ctx) error {
		log.Warn("backend restart requested by user")
		select {
		case RestartCh <- struct{}{}:
		default:
		}
		return ok(c, fiber.Map{"restarting": true})
	}
}

// poweroffHandler asks the hub to shut down gracefully and power the board
// off — the safe way to pull an SD card. The board itself is powered off by a
// host-side systemd watcher (doimus-poweroff.path on the image) reacting to
// the flag the backend writes after its graceful shutdown completes, so the
// container needs no privileges and the database is closed before power is cut.
// POST /api/v1/system/poweroff
func poweroffHandler(log *slog.Logger) fiber.Handler {
	return func(c *fiber.Ctx) error {
		log.Warn("board poweroff requested by user")
		select {
		case PoweroffCh <- struct{}{}:
		default:
		}
		return ok(c, fiber.Map{"powering_off": true})
	}
}

// readSSHFlag reports whether the named SSH flag file currently reads "on".
// An absent or unreadable file is off, so a fresh board starts closed.
func readSSHFlag(path string) bool {
	raw, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	return strings.TrimSpace(strings.ToLower(string(raw))) == "on"
}

// getSSHHandler reports the board's SSH state. `desired` is what the user
// asked for via the toggle; `active` is what the host's sshd is actually
// doing, as reported back by the host-side watcher. `supported` is whether
// that watcher ever reported back: the watcher writes the active flag on
// every boot and every change, so its absence means no watcher (dev, a
// hand-rolled compose) — the app hides the toggle there instead of
// pretending to control something.
// GET /api/v1/system/ssh
func getSSHHandler(log *slog.Logger) fiber.Handler {
	return func(c *fiber.Ctx) error {
		_, statErr := os.Stat(config.SSHActivePath())
		return ok(c, fiber.Map{
			"desired":   readSSHFlag(config.SSHDesiredPath()),
			"active":    statErr == nil && readSSHFlag(config.SSHActivePath()),
			"supported": statErr == nil,
		})
	}
}

// setSSHHandler records whether SSH on the board should be exposed. The hub
// writes the desired state to a flag in the data directory; a host-side
// systemd watcher (doimus-ssh-sync.path on the image) starts or stops sshd
// to match and writes the outcome back, which is what GET then reports.
// POST /api/v1/system/ssh {"enabled": true|false}
func setSSHHandler(log *slog.Logger) fiber.Handler {
	return func(c *fiber.Ctx) error {
		var body struct {
			Enabled *bool `json:"enabled"`
		}
		if err := c.BodyParser(&body); err != nil || body.Enabled == nil {
			return badRequest(c, "invalid request body: expected {\"enabled\": true|false}")
		}

		want := "off"
		if *body.Enabled {
			want = "on"
		}
		if err := os.WriteFile(config.SSHDesiredPath(), []byte(want+"\n"), 0644); err != nil {
			return serverError(c, log, fmt.Errorf("write ssh flag: %w", err))
		}

		log.Warn("board ssh state requested", "enabled", *body.Enabled)
		return ok(c, fiber.Map{
			"desired": *body.Enabled,
			"active":  readSSHFlag(config.SSHActivePath()),
		})
	}
}

// getPairingPinHandler returns the hub's current pairing PIN so a user can read
// it in the app and hand it to someone joining the household.
//
// config.yaml only ever stores a bcrypt hash, so the plaintext is read back from
// the 0600 pairing-pin.txt file that first boot and rotation keep in sync — the
// same file `doimus pin` reads. Without this, the only way to surface a code in
// the app was to rotate it, which is a strange thing to ask of someone who just
// wants to invite their partner.
// GET /api/v1/system/pin
func getPairingPinHandler(log *slog.Logger) fiber.Handler {
	return func(c *fiber.Ctx) error {
		raw, err := os.ReadFile(config.PinFilePath())
		if err != nil {
			if os.IsNotExist(err) {
				return notFound(c, "pairing PIN not available — rotate the PIN to issue a new one")
			}
			return serverError(c, log, fmt.Errorf("read pairing pin file: %w", err))
		}

		pin := strings.TrimSpace(string(raw))
		if pin == "" {
			return notFound(c, "pairing PIN not available — rotate the PIN to issue a new one")
		}

		return ok(c, fiber.Map{"pin": pin})
	}
}

// setupPinHandler serves the pairing PIN during the first-run claim window.
//
// A first-time user has no way to read the PIN: it lives on the hub's disk, its
// logs, or behind GET /api/v1/system/pin — which itself requires a session, and
// a session requires the PIN. This endpoint breaks that circle by handing the
// PIN to the app while the hub has never been paired, and only while it has
// never been paired: the first successful pairing (see pairHandler) records
// that fact, after which this returns 404 forever.
//
// GET /api/v1/setup/pin
func setupPinHandler(store *registry.Store, log *slog.Logger) fiber.Handler {
	return func(c *fiber.Ctx) error {
		if store != nil {
			paired, err := store.GetEncryptedConfig(registry.HubConfigKeyPaired)
			if err != nil {
				return serverError(c, log, fmt.Errorf("read paired state: %w", err))
			}
			if paired != "" {
				return notFound(c, "this hub has already been paired")
			}
		}

		raw, err := os.ReadFile(config.PinFilePath())
		if err != nil {
			if os.IsNotExist(err) {
				return notFound(c, "pairing PIN not available yet")
			}
			return serverError(c, log, fmt.Errorf("read pairing pin file: %w", err))
		}

		pin := strings.TrimSpace(string(raw))
		if pin == "" {
			return notFound(c, "pairing PIN not available yet")
		}

		return ok(c, fiber.Map{"pin": pin})
	}
}
func rotatePinHandler(ph *pinHolder, log *slog.Logger) fiber.Handler {
	return func(c *fiber.Ctx) error {
		newPin, err := config.GeneratePIN()
		if err != nil {
			return serverError(c, log, fmt.Errorf("generate pin: %w", err))
		}

		newPinHash, err := config.HashPIN(newPin)
		if err != nil {
			return serverError(c, log, fmt.Errorf("hash pin: %w", err))
		}

		// Update in-memory pin hash atomically.
		ph.set(newPinHash)

		// Persist to config file on disk.
		configMu.Lock()
		defer configMu.Unlock()

		if err := config.SetPinHash(newPinHash); err != nil {
			return serverError(c, log, err)
		}

		// Keep the on-disk recovery copy in sync with the live code.
		if err := config.WritePinFile(newPin); err != nil {
			log.Warn("failed to update pairing PIN file", "error", err)
		}

		return ok(c, fiber.Map{"pin": newPin})
	}
}

// ─── response helpers ─────────────────────────────────────────────────────────

func ok(c *fiber.Ctx, data any) error {
	return c.JSON(apiResponse{Data: data})
}

func created(c *fiber.Ctx, data any) error {
	return c.Status(fiber.StatusCreated).JSON(apiResponse{Data: data})
}

func badRequest(c *fiber.Ctx, msg string) error {
	return c.Status(fiber.StatusBadRequest).JSON(apiResponse{Error: &msg})
}

func notFound(c *fiber.Ctx, msg string) error {
	return c.Status(fiber.StatusNotFound).JSON(apiResponse{Error: &msg})
}

func serverError(c *fiber.Ctx, log *slog.Logger, err error) error {
	log.Error("internal server error", "error", err, "path", c.Path(), "method", c.Method())
	msg := "Internal Server Error"
	return c.Status(fiber.StatusInternalServerError).JSON(apiResponse{Error: &msg})
}

// securityHeadersMiddleware sets browser security headers on all responses.
func securityHeadersMiddleware() fiber.Handler {
	return func(c *fiber.Ctx) error {
		c.Set("X-Frame-Options", "DENY")
		c.Set("X-Content-Type-Options", "nosniff")
		c.Set("X-XSS-Protection", "0")
		c.Set("Referrer-Policy", "no-referrer")
		c.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		if c.Protocol() == "https" {
			c.Set("Strict-Transport-Security", "max-age=63072000; includeSubDomains")
		}
		return c.Next()
	}
}

// requireJSONContent rejects POST/PUT/PATCH without application/json Content-Type.
// Uses prefix matching so "application/json; charset=utf-8" is also accepted.
func requireJSONContent() fiber.Handler {
	return func(c *fiber.Ctx) error {
		method := c.Method()
		if method == "POST" || method == "PUT" || method == "PATCH" {
			ct := c.Get("Content-Type")
			// The restore endpoint uploads a multipart archive, not JSON.
			if strings.HasPrefix(ct, "multipart/form-data") && c.Path() == "/api/v1/system/restore" {
				return c.Next()
			}
			if ct != "" && !strings.HasPrefix(ct, "application/json") {
				msg := "Content-Type must be application/json"
				return c.Status(fiber.StatusUnsupportedMediaType).JSON(apiResponse{
					Error: &msg,
				})
			}
		}
		return c.Next()
	}
}

// extractWebSocketToken extracts the JWT from the Authorization header (preferred)
// or falls back to the ?token= query parameter for backward compatibility.
func extractWebSocketToken(c *fiber.Ctx) string {
	header := c.Get(fiber.HeaderAuthorization)
	if len(header) >= 8 && header[:7] == "Bearer " {
		return header[7:]
	}
	return c.Query("token")
}

// isAllowedOrigin checks if the given origin should be allowed by CORS.
// The mobile app uses Ktor HTTP client (not a browser) so CORS is only
// relevant for dev tooling and defense-in-depth against malicious web pages.
// Allowed: localhost variants + RFC 1918 private network ranges.
func isAllowedOrigin(origin string) bool {
	for _, prefix := range []string{"http://", "https://"} {
		if !strings.HasPrefix(origin, prefix) {
			continue
		}
		host := strings.TrimPrefix(origin, prefix)
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		ip := net.ParseIP(host)
		if ip == nil {
			// Not a raw IP — might be a hostname. Allow "localhost" by name.
			if host == "localhost" {
				return true
			}
			return false
		}
		// Allow loopback (127.0.0.1, ::1), private (RFC 1918), and Android emulator.
		return ip.IsLoopback() || ip.IsPrivate() || ip.Equal(net.ParseIP("10.0.2.2"))
	}
	return false
}
