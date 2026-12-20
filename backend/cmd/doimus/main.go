package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
	// Embed the IANA timezone database so time.LoadLocation works for the
	// automation scheduler even on images that ship no tzdata.
	_ "time/tzdata"

	"github.com/doimus/backend/config"
	"github.com/doimus/backend/internal/ai"
	"github.com/doimus/backend/internal/api"
	"github.com/doimus/backend/internal/automation"
	"github.com/doimus/backend/internal/catalog"
	"github.com/doimus/backend/internal/entitlement"
	"github.com/doimus/backend/internal/mcp"
	"github.com/doimus/backend/internal/plugin"
	"github.com/doimus/backend/internal/presence"
	"github.com/doimus/backend/internal/pushrelay"
	"github.com/doimus/backend/internal/registry"
	"github.com/doimus/backend/internal/weather"
	"github.com/gofiber/fiber/v2"
)

// resolveLogLevel maps DOIMUS_LOG_LEVEL to a log level. A valid value always wins;
// an empty or unrecognised value falls back to the environment default — debug for
// development, info for production. The bool reports a value that was set but
// unrecognised, so the caller can warn about it.
func resolveLogLevel(env, raw string) (slog.Level, bool) {
	if raw != "" {
		var lvl slog.Level
		if err := lvl.UnmarshalText([]byte(raw)); err == nil {
			return lvl, false
		}
	}

	fallback := slog.LevelInfo
	if env != "production" {
		fallback = slog.LevelDebug
	}
	return fallback, raw != ""
}

func main() {
	// `doimus pin ...` runs without starting the hub, so it stays usable when the
	// stored session is invalid and the pairing code has been lost.
	if len(os.Args) > 1 && os.Args[1] == "pin" {
		if err := runPinCommand(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
		return
	}

	// `doimus backup` / `doimus restore` operate on the data directory without
	// starting the hub, so they stay usable when the hub is stopped.
	if len(os.Args) > 1 && os.Args[1] == "backup" {
		if err := runBackupCommand(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "restore" {
		if err := runRestoreCommand(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
		return
	}

	startTime := time.Now()

	// ── 1. Logger ──────────────────────────────────────────────────────────────
	env := os.Getenv("DOIMUS_ENV")
	logLevel := os.Getenv("DOIMUS_LOG_LEVEL")
	var log *slog.Logger
	var err error

	// Build a handler that respects DOIMUS_LOG_LEVEL (e.g. "debug", "info", "warn", "error").
	// When unset — or set to something unrecognised — development=debug, production=info.
	// The output is JSON on one line per record: the Docker log pipeline and the
	// hub's own log parsing both read it.
	level, invalidLevel := resolveLogLevel(env, logLevel)
	if invalidLevel {
		fmt.Fprintf(os.Stderr, "invalid DOIMUS_LOG_LEVEL=%q, using default\n", logLevel)
	}

	log = slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level:     level,
		AddSource: true,
	}))

	// ── 2. Config ──────────────────────────────────────────────────────────────
	cfg, err := config.Load()
	if err != nil {
		log.Error("load config", "error", err)
		os.Exit(1)
	}

	// A poweroff request flag that was never consumed (no host watcher, or the
	// board lost power mid-shutdown) must not linger: the image's path unit
	// would see it at next boot and power the board off again.
	// Same for an SSH toggle left in limbo after a crash.
	for _, p := range []string{config.PoweroffFlagPath(), config.SSHDesiredPath(), config.SSHActivePath()} {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			log.Warn("could not remove stale state flag", "error", err, "path", p)
		}
	}

	// Resolve the dedicated plugin uid (doimus-plugins) before any plugin can
	// start: plugin processes run under it with a scrubbed environment and their
	// own state directory, so the hub's secrets (config.yaml with server.secret
	// and jwt_secret, doimus.db, pairing-pin.txt) are not readable to them.
	if warning := plugin.ConfigurePluginIsolation(config.DataDirectory(), log); warning != "" {
		log.Warn("plugin sandbox reduced", "reason", warning)
	}

	// ── 2b. Node.js pre-flight check (SC-P3-06) ───────────────────────────────
	if info, err := os.Stat(cfg.Plugins.NodePath); err != nil || info.IsDir() {
		log.Warn("Node.js binary not found or not a file — plugin sandbox will not work",
			"node_path", cfg.Plugins.NodePath,
			"error", err,
		)
	} else if info.Mode()&0100 == 0 {
		log.Warn("Node.js binary is not executable — plugin sandbox will not work",
			"node_path", cfg.Plugins.NodePath,
		)
	} else {
		// Verify the binary actually runs
		cmd := exec.Command(cfg.Plugins.NodePath, "--version")
		if out, err := cmd.Output(); err != nil {
			log.Warn("Node.js binary failed to run — plugin sandbox may not work",
				"node_path", cfg.Plugins.NodePath,
				"error", err,
			)
		} else {
			log.Info("Node.js detected", "version", strings.TrimSpace(string(out)))
		}
	}

	// ── 3. Log PIN ─────────────────────────────────────────────────────────────
	log.Info("Doimus starting",
		"version", api.Version,
		"port", cfg.Server.Port,
	)
	if cfg.GeneratedPin != "" {
		// The PIN is the hub's master credential: anyone who pairs with it gets
		// full access. It is written to the PIN file (mode 0600) and must not
		// also reach the log — the log is exactly where it would be archived
		// and read by anyone who can reach the host's logs.
		log.Warn("A new pairing PIN was generated and saved. Read it from the PIN file to pair the mobile app.",
			"file", config.PinFilePath(),
		)
		if err := config.WritePinFile(cfg.GeneratedPin); err != nil {
			log.Warn("failed to write pairing PIN file", "error", err)
		}
	} else {
		log.Info("Pairing PIN is already configured (hash stored)")
	}

	// ── 4. SQLite registry ────────────────────────────────────────────────────
	store, err := registry.NewStore(cfg.Storage.Path, cfg.Server.Secret)
	if err != nil {
		log.Error("open sqlite", "error", err)
		os.Exit(1)
	}

	reg, err := registry.NewRegistry(store)
	if err != nil {
		log.Error("init registry", "error", err)
		os.Exit(1)
	}

	// ── 5. WebSocket hub ──────────────────────────────────────────────────────
	hub := api.NewHub(log)

	// ── 6. Automation engine ──────────────────────────────────────────────────
	// Hub default timezone for time rules that carry none of their own.
	var hubTimezone *time.Location
	if cfg.Timezone != "" {
		loc, err := time.LoadLocation(cfg.Timezone)
		if err != nil {
			log.Warn("invalid hub timezone; falling back to the system local zone",
				"timezone", cfg.Timezone, "error", err)
		} else {
			hubTimezone = loc
		}
	}
	eng, err := automation.NewEngine(store, reg, hub, log, hubTimezone)
	if err != nil {
		log.Error("init automation engine", "error", err)
		os.Exit(1)
	}

	// Wire automation engine to registry state changes
	reg.SetOnStateChange(eng.EvaluateDeviceChange)

	// ── 6b. Periodic maintenance (retention + WAL) ─────────────────────────────
	//
	// Everything here is time-bounded or age-pruned, so an hourly cadence is
	// ample and keeps the cost off the request and device-write paths. The
	// timeline and sample prunes used to run on every state write instead; on a
	// board with an SD-card SQLite that was a cross-device table scan per write.
	go func() {
		ticker := time.NewTicker(1 * time.Hour)
		defer ticker.Stop()
		for range ticker.C {
			if err := store.PruneExecutionLogs(); err != nil {
				log.Warn("prune execution logs", "error", err)
			}
			if err := store.PruneRefreshTokens(time.Now()); err != nil {
				log.Warn("prune refresh tokens", "error", err)
			}
			if err := store.PruneDeviceTimeline(); err != nil {
				log.Warn("prune device timeline", "error", err)
			}
			if err := store.RollupDeviceSamples(time.Now()); err != nil {
				log.Warn("rollup device samples", "error", err)
			}
			if err := store.PruneDeviceSamples(); err != nil {
				log.Warn("prune device samples", "error", err)
			}
			if err := store.PruneDeviceRollups(); err != nil {
				log.Warn("prune device rollups", "error", err)
			}
			if err := store.PruneRevokedTokens(); err != nil {
				log.Warn("prune revoked tokens", "error", err)
			}
			if err := store.PrunePluginLogs(); err != nil {
				log.Warn("prune plugin logs", "error", err)
			}
			// Checkpoint last: it folds the deletes above back into the main
			// database file and truncates the -wal.
			if err := store.CheckpointWAL(); err != nil {
				log.Warn("checkpoint wal", "error", err)
			}
		}
	}()

	// ── 7. Plugin manager ──────────────────────────────────────────────────────
	mgr, err := plugin.NewManager(
		store,
		reg,
		hub,
		cfg.Plugins.NodePath,
		cfg.Plugins.InstallDir,
		config.DataDirectory(),
		cfg.Plugins.NodeHeapMB,
		log,
	)
	if err != nil {
		log.Error("init plugin manager", "error", err)
		os.Exit(1)
	}

	// ── 7a. Paid plan (free accessory allowance) ──────────────────────────────
	// The entitlement record is a cache of the last store purchase a paired
	// client pushed. Reconcile stamps the hub's read-only flag on accessories
	// beyond the free allowance and clears it when the hub is unlocked. It runs
	// on startup, after every registration, when a client pushes a new plan,
	// and hourly so an expiring plan re-applies the cap even when no client is
	// around.
	ent := entitlement.New(store)
	// Development escape hatch: a hub that already runs more accessories than
	// the free allowance must not be locked out by an upgrade. Nothing is
	// released yet, but this keeps the dev hub honest and gives a supported way
	// to stage the cap before launch.
	capEnabled := os.Getenv("DOIMUS_ACCESSORY_CAP") != "off"
	reconcileAccessories := func() {
		if !capEnabled {
			return
		}
		changed := ent.Reconcile(reg.GetAll())
		for _, d := range changed {
			if err := reg.Save(d); err != nil {
				log.Error("save accessory limit flag", "device_id", d.ID, "error", err)
				continue
			}
			hub.Broadcast("device_updated", d.SyncJSON())
		}
	}
	if capEnabled {
		mgr.SetAccessoryReconciler(reconcileAccessories)
		reconcileAccessories()
		go func() {
			ticker := time.NewTicker(time.Hour)
			defer ticker.Stop()
			for range ticker.C {
				reconcileAccessories()
			}
		}()
	} else {
		log.Warn("free accessory cap disabled by DOIMUS_ACCESSORY_CAP=off")
	}

	// Let automations actuate hardware: without this the engine only mutates the
	// hub's cached state and never sends a command to the plugin sandbox.
	eng.SetCommandForwarder(mgr)

	// Sun triggers need the hub's coordinates. Read them live from the store
	// so changing the location takes effect without a restart. Hub-first
	// with legacy weather_* fallback — see registry.GetHubCoordinates.
	eng.SetSunLocationProvider(func() (float64, float64, bool) {
		return store.GetHubCoordinates()
	})

	// Dev-only: symlink and register locally developed plugins so they can be
	// tested without cloning. Only enabled explicitly in development.
	if env != "production" {
		if localPluginsDir := os.Getenv("DOIMUS_LOCAL_PLUGINS"); localPluginsDir != "" {
			n, err := mgr.RegisterLocalPlugins(localPluginsDir)
			if err != nil {
				log.Warn("register local plugins failed", "error", err)
			} else if n > 0 {
				log.Info("registered local plugins from development source", "count", n)
			}
		}
	}

	mgr.RestartRunning()
	mgr.StartLivenessMonitor()

	// ── 7a. OAuth token auto-refresh ───────────────────────────────────────────
	oauthRefresher := registry.NewOAuthRefresher(store, log, 15*time.Minute, 1*time.Hour, mgr.GetOAuthProvider, func(pluginID string, tokens *registry.OAuthTokens) {
		if tokens != nil {
			mgr.SetOAuthTokens(pluginID, &plugin.OAuthTokenData{
				AccessToken:  tokens.AccessToken,
				RefreshToken: tokens.RefreshToken,
				TokenType:    tokens.TokenType,
				ExpiresAt:    tokens.ExpiresAt,
			})
		}
	})
	defer oauthRefresher.Stop()

	// ── 7b. Weather service (reads config from encrypted store) ───────────────
	// The hub broadcast is passed in so every successful poll pushes a
	// device_updated event: the weather card appears and refreshes live
	// in connected apps, like any plugin-owned device.
	weatherSvc := weather.New(store, reg, log, hub.Broadcast)
	if err := weatherSvc.Start(); err != nil {
		log.Warn("weather service start", "error", err)
	}
	defer weatherSvc.Stop()

	// ── 7c. Push notifications (built-in relay client) ────────────────────────
	// Push is hub infrastructure, not a plugin: the relay credential is a secret
	// and belongs in the encrypted store, and the hub only ever holds a key
	// scoped to its own devices.
	pushSvc := pushrelay.New(store, log)
	defer pushSvc.Stop()

	if pushSvc.Status().Enabled {
		go func() {
			if err := pushSvc.Enroll(context.Background()); err != nil {
				log.Warn("push relay enroll", "error", err)
			}
		}()
	}

	// Chain push onto the registry hook alongside the automation engine. The hook
	// fires with the registry lock released, so evaluating rules here cannot
	// deadlock, and the queue it feeds is bounded so a device event never stalls.
	previousOnStateChange := reg.OnStateChangeHook()
	reg.SetOnStateChange(func(deviceID string, state map[string]any) {
		if previousOnStateChange != nil {
			previousOnStateChange(deviceID, state)
		}
		pushSvc.HandleStateChange(deviceID, state)
	})

	// Drop push's change-detection baseline when a device is deleted, so a device
	// re-added under the same id in an already-active state still alerts instead
	// of being suppressed by a stale baseline. Deleting an accessory also frees
	// a slot in the free allowance, so the next one in line is promoted here.
	previousOnDeviceRemoved := reg.OnDeviceRemovedHook()
	reg.SetOnDeviceRemoved(func(deviceID string) {
		if previousOnDeviceRemoved != nil {
			previousOnDeviceRemoved(deviceID)
		}
		reconcileAccessories()
	})

	// Push device_added to connected apps so devices registered by hub
	// subsystems at runtime (e.g. the weather sensor, once its API key is
	// saved) appear in the home grid without an app reconnect.
	reg.SetOnDeviceAdded(func(d *registry.Device) {
		hub.Broadcast("device_added", d.SyncJSON())
	})

	// ── 7d. People-at-home aggregate (hub-owned virtual sensor) ──────
	// Counts every device reporting an occupancy capability onto the
	// hidden "people-at-home" sensor, so automations can trigger on the
	// household count ("when people_home becomes 0") without the engine
	// knowing about presence.
	presenceAgg := presence.New(reg, log, hub.Broadcast)
	presenceAgg.Start()

	// ── 7e. AI Engine (Needle 3 — built-in offline voice control) ───────
	// Downloading and loading the model must not delay hub startup.
	var aiEngine *ai.Engine
	if cfg.AI.Enabled {
		modelPath := filepath.Join(config.DataDirectory(), "models", "needle3.cact")
		aiEngine = ai.New(ai.Config{
			AllowSensitiveControl: cfg.AI.AIAllowSensitive,
			AllowAllDevices:       cfg.AI.AIAllowAllDevices,
		}, log.Info)
		go func(engine *ai.Engine) {
			client, loadErr := ai.DefaultClient(modelPath)
			if loadErr != nil {
				log.Warn("AI engine failed to initialize Needle model, voice control unavailable",
					"path", modelPath, "error", loadErr)
				return
			}
			engine.SetClient(client)
			engine.MarkCold()
			log.Info("AI engine loaded", "model", modelPath)
			// Warm up: the first inference pays full prefill, so run a
			// throwaway turn now rather than on the first user request.
			if _, warmErr := engine.Classify("turn on the light", ai.BuildToolSet(nil), nil); warmErr != nil {
				log.Warn("AI engine warmup failed", "error", warmErr)
			} else {
				engine.ResetHistory()
				engine.MarkWarm()
				log.Info("AI engine warmed up")
			}
		}(aiEngine)
	} else {
		log.Info("AI engine disabled in config")
	}

	// Let automation "notify" actions deliver through the push relay. Without
	// this, notify actions are logged and skipped.
	eng.SetNotifier(func(title, body string) {
		pushSvc.Notify(pushrelay.Notification{Title: title, Body: body})
	})

	// ── 8. Fiber app ───────────────────────────────────────────────────────────
	app := fiber.New(fiber.Config{
		AppName:               "Doimus",
		DisableStartupMessage: false,
		ReadTimeout:           30 * time.Second,
		WriteTimeout:          30 * time.Second,
		IdleTimeout:           120 * time.Second,
		BodyLimit:             200 << 20, // 200 MB — backup archives include plugin source and can exceed the default 4 MB
		ErrorHandler: func(c *fiber.Ctx, err error) error {
			code := fiber.StatusInternalServerError
			msg := "Internal Server Error"
			if e, ok := err.(*fiber.Error); ok {
				code = e.Code
				msg = e.Message
			}
			return c.Status(code).JSON(fiber.Map{"data": nil, "error": msg})
		},
	})

	// ── 9. Routes ──────────────────────────────────────────────────────────
	// Plaintext HTTP/WS on :8765: the mobile client uses `http://` and `ws://`
	// exclusively. Terminate TLS at a reverse proxy if the hub is ever exposed
	// beyond the LAN.
	// ── 7d. MCP endpoint for agents (off unless the user enables it) ─────────
	// Hub infrastructure rather than a plugin: it is an interface to the
	// accessories the hub already owns, served behind the hub's own auth on
	// the one port the hub already exposes.
	mcpSvc := mcp.New(mcp.Deps{
		Store:     store,
		Registry:  reg,
		Engine:    eng,
		Manager:   mgr,
		Log:       log,
		StartTime: startTime,
		Version:   api.Version,
		Broadcast: hub.Broadcast,
	})

	addr := fmt.Sprintf(":%d", cfg.Server.Port)

	api.SetupRoutes(
		app, reg, eng, mgr, pushSvc, hub,
		catalog.CatalogJSON,
		cfg.Server.JWTSecret,
		cfg.Server.PinHash,
		startTime,
		log,
		store,
		config.DataDirectory(),
		oauthRefresher,
		aiEngine,
		mcpSvc,
		ent,
		reconcileAccessories,
	)

	// ── 11. system_stats broadcast ─────────────────────────────────────────
	sysStatsStop := make(chan struct{})
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		var prevUsage, prevTotal uint64
		for {
			select {
			case <-sysStatsStop:
				return
			case <-ticker.C:
				var ms runtime.MemStats
				runtime.ReadMemStats(&ms)
				cpuPct := float64(0)
				usage, total, err := readCPUStats()
				if err == nil && prevTotal > 0 {
					dUsage := usage - prevUsage
					dTotal := total - prevTotal
					if dTotal > 0 {
						cpuPct = float64(dUsage) / float64(dTotal) * 100
					}
				}
				prevUsage, prevTotal = usage, total
				api.LastCpuPercent.Store(uint64(cpuPct * 100))
				hub.Broadcast("system_stats", fiber.Map{
					"rss_mb":      api.RssMb(),
					"memory_mb":   float64(ms.Alloc) / 1024 / 1024,
					"cpu_percent": cpuPct,
				})
			}
		}
	}()

	// ── 12. Shutdown handling ─────────────────────────────────────────────
	shutdown := make(chan os.Signal, 1)
	signal.Notify(shutdown, syscall.SIGINT, syscall.SIGTERM)

	// ── 13. Listen ─────────────────────────────────────────────────────────
	go func() {
		log.Info("listening (HTTP)", "addr", addr)
		if err := app.Listen(addr); err != nil {
			log.Error("listen", "error", err)
			os.Exit(1)
		}
	}()

	// Wait for shutdown signal (SIGINT/SIGTERM), a restart request, or a
	// poweroff request
	isRestart := false
	isPoweroff := false
	select {
	case sig := <-shutdown:
		log.Info("shutting down", "signal", sig.String())
	case <-api.RestartCh:
		log.Info("restart requested, shutting down gracefully")
		isRestart = true
	case <-api.PoweroffCh:
		log.Info("poweroff requested, shutting down gracefully")
		isPoweroff = true
	}

	// Graceful shutdown
	log.Info("stopping plugin sandboxes...")
	mgr.StopAll()

	log.Info("stopping automation engine...")
	eng.Stop()

	log.Info("stopping weather service...")
	weatherSvc.Stop()

	close(sysStatsStop)

	log.Info("stopping HTTP server...")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := app.ShutdownWithContext(shutdownCtx); err != nil {
		log.Error("HTTP server shutdown error", "error", err)
	}

	log.Info("closing database...")
	if err := store.Close(); err != nil {
		log.Error("database close error", "error", err)
	}

	if isRestart {
		log.Info("restarting process...")
		execPath, err := os.Executable()
		if err == nil {
			_ = syscall.Exec(execPath, os.Args, os.Environ())
		}
		log.Error("restart exec failed, exiting", "error", err)
	}

	if isPoweroff {
		requestBoardPoweroff(log)
	}

	log.Info("shutdown complete")
}

// requestBoardPoweroff asks the host to cut power to the board. It runs after
// the graceful shutdown above has stopped every plugin and closed the
// database, so the SD card is safe to remove the moment the board powers off.
//
// The hub container is unprivileged and cannot power off the board itself.
// Instead it drops a flag file into the data directory — which the Doimus
// image bind-mounts from the host's /opt/doimus/data — and a host-side
// systemd path unit (doimus-poweroff.path, installed by the image and by
// `make deploy`) watches it and powers the board off. Deployments without the
// watcher (dev, a hand-rolled compose) keep running: the flag is removed
// again and the failure is logged loudly instead of silently pretending the
// board went off.
func requestBoardPoweroff(log *slog.Logger) {
	flag := config.PoweroffFlagPath()
	if err := os.WriteFile(flag, []byte("poweroff requested\n"), 0644); err != nil {
		log.Error("could not write poweroff flag", "error", err, "path", flag)
		return
	}
	_ = exec.Command("sync").Run()
	log.Info("poweroff flag written, waiting for the host to power off the board", "path", flag)

	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(flag); os.IsNotExist(err) {
			// The host watcher consumed the flag — the board is powering off.
			return
		}
		time.Sleep(200 * time.Millisecond)
	}

	// No watcher consumed the flag: this deployment cannot power off the board.
	if err := os.Remove(flag); err != nil {
		log.Warn("could not remove unconsumed poweroff flag", "error", err)
	}
	log.Error("board poweroff did not happen — no host watcher for the poweroff flag (installed by the Doimus image and `make deploy`)")
}
