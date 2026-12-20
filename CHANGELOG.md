# Changelog

All notable changes to the Doimus hub are documented here.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and this project
adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added

- Hub-owned capability vocabulary (`internal/capability`): type/unit/writable/label definitions for
  common state keys (`on`, `brightness`, `temperature`, `power`, `battery`, …), served at
  `GET /api/v1/capabilities` so clients and automations share one definition. Unknown plugin keys
  remain allowed. Known capability values are type-checked on REST device sets and automation
  saves; automation `set_device` actions are rejected when a target device does not declare the
  key.
- Migration backups now include each plugin's `plugin-data/` state directory (sessions, local
  keys, caches) so a restored hub keeps its plugin links; safe backups deliberately omit it
  because it can contain plaintext vendor tokens. Restore validates and stages those files with
  the same path containment and rollback safety copy as plugin sources.
- `GET /api/v1/devices/:id/samples.csv` exports the last 24 h consumption samples (power, current,
  voltage, energy, temperature, humidity) as CSV.
- Hourly device sample rollups (`device_sample_rollups`): min/avg/max/count for power, current,
  voltage, energy, temperature and humidity, computed hourly in maintenance (90-day retention) and
  served at `GET /api/v1/devices/:id/rollups?metric=temperature&hours=168`.

### Reliability

- Plugin start now waits for the runner's `started` reply (20 s timeout). A plugin that fails to
  load or whose `start()` blocks is marked `error` instead of being reported as running.
- Running plugins are monitored by the 30 s memory sample as a heartbeat; two minutes without one
  marks the plugin unresponsive and restarts it. Automatic restarts are capped at 10 consecutive
  failures, then pause with a `plugin_restart_limit` warning (the count now survives hub restarts
  and resets after 10 minutes of stable uptime).
- Forwarded device commands carry a `command_id` and wait up to 15 s for the plugin's
  `command_result` acknowledgement. Rejections, timeouts and undeliverable commands (sandbox down
  or write buffer full) are logged as warnings/errors instead of silently dropped, and counted in
  `GET /api/v1/plugins/:id/health` (`commands_sent`, `commands_failed`, `last_command_error`).
- `GET /api/v1/system/health` stays 200/`ok` but now includes `plugins_error` and
  `plugins_installing`; `/metrics` adds `doimus_plugin_status`, `doimus_plugin_restart_count` and
  `doimus_plugin_commands_failed_total`.
- `npm install`/`npm ci` during plugin install, update and rollback now has a 5-minute timeout.
- Automation `set_device` actions now wait for the plugin's command acknowledgement; a rejected or
  undelivered command fails the action (`automation_error` event and an error entry in the execution
  log) instead of being dropped after the cache write.
- Per-plugin CPU usage is sampled every 30 s on Linux (from `/proc/<pid>/stat`) and exposed as
  `cpu_percent` in plugin health and `doimus_plugin_cpu_percent` in `/metrics`.
- Orphaned devices and metadata noise are cleaned every 30 minutes while the hub runs, not only at
  boot.
- `maxLength` in config schemas is now enforced by the hub (previously ignored).

### Security

- Plugin processes now run under a separate unprivileged `doimus-plugins` uid (created by the
  container image) instead of sharing the hub's user. The hub keeps only `CAP_SETUID`/`CAP_SETGID`
  via `setpriv` in the entrypoint, so plugins can no longer read `config.yaml` (which holds the
  hub secrets), `doimus.db`, its WAL/SHM sidecars, or `pairing-pin.txt`. Each plugin receives a
  scrubbed environment and its own writable state directory under `<data>/plugin-data/<package>`
  (also its working directory); existing state files are migrated on first run. The hub data dir
  is `0711` and SQLite sidecars are forced to `0600`. Where uid separation is unavailable a
  reduced-isolation warning is surfaced as before (now falling back to PID/mount namespaces).
- JWT signing now uses a separate `server.jwt_secret` instead of `server.secret` (the at-rest
  encryption key). Safe backups redact it and restores inherit the live value. Upgrading generates
  a new signing secret once, so existing access tokens are rejected on first refresh — paired apps
  recover automatically via their refresh token.
- The `camera` permission (`mjpeg_frame`, `image`, `webrtc_signaling`) and the new `mjpeg_frame`/
  `image` gates are now enforced on the Go side of the sandbox boundary; the runner-side check in
  the same Node process was not a security control.
- MCP now authenticates with its own dedicated bearer token (shown in the MCP config endpoint,
  rotatable) instead of sharing the app's admin JWT, so a leaked agent token cannot install
  plugins, restore backups or rotate the PIN. JWTs carry a `scope` claim and the admin middleware
  rejects tokens with a non-admin scope.
- `/setup` short-code entry gets its own 10/min per-IP limiter; non-restore API requests are capped
  at 4 MB (restore keeps the 200 MB limit); plugin config string values are capped at 64 KiB.

### Fixed

- Plugin `git clone` during install now has a 120 s timeout (it was the only git subprocess without one).
- Schema migrations whose SQL and tracking row could be split by a crash now commit atomically in a
  transaction.
- Deleting a device removes its `device_state_timeline` rows along with its samples and energy data.
- Plugin restart counts persist across hub restarts; the crash-backoff comment now matches the
  actual 10/20/40/80/120 s sequence.

## [1.0.1] - 2026-10-23

### Changed

- The repository history was squashed into a single commit on 2026-10-21. The `v1.0.0` tag
  now points at that squashed baseline, so it also carries the smoke-script and Tor-removal
  work that had not been released yet.

### Added

- `make smoke` (`scripts/smoke-image.sh`) runs the built hub image the way a board runs it and asserts
  it actually serves: health endpoint, container uid 1000, Node sandbox runtime and `git`, data-dir
  permissions, a real PIN pairing round-trip, and auth enforcement. The `container` CI job now runs it
  against the image before publishing, so an image that builds but cannot start fails the pipeline
  instead of shipping as `latest` to flashed boards.

### Removed

- Remote access over Tor. The `.onion` hidden service, its `tor` sidecar and the
  `/api/v1/remote/*` endpoints are gone, along with the `tor:` config block. Remote access is
  being rebuilt as an operator-run, opt-in tunnel — nothing routes through Doimus
  infrastructure; until it ships, the hub is local-network only.

### Fixed

- A locally developed plugin no longer resolves its dependencies against the host's
  `node_modules`. The dev stack bind-mounts the workspace into the container, and Node
  resolves a plugin's `require` from the real path of the file that asks — so an `npm
  install` or a repo recreate on the host took the running plugin down with it (measured on
  a live hub: the camera plugin crash-looped for three hours with "Cannot find module
  'mqtt'", and the camera channel was down the whole time). A local plugin's directory is
  now owned by the container: the source is symlinked to the host so an edit is still live,
  the dependency tree is installed here, and the sandbox runs plugins with
  `--preserve-symlinks` so the resolution stays inside that directory.

## [1.0.0] - 2026-09-28

First tagged release.

### Added

- Local-first hub: Go backend with SQLite storage, JWT access tokens with single-use rotating
  refresh tokens, and PIN pairing.
- Per-plugin Node sandbox with PID/mount namespaces and resource limits.
- Automation engine: time and device-state triggers, AND/OR groups, device-type and metadata
  targeting, and execution logs.
- Plugin ecosystem support: config schema validation, health checks, two-phase updates and git
  rollback.
- Energy monitoring (daily/monthly kWh with an optional tariff), device timeline and history.
- Push notifications through the hosted relay, with an alert catalog, per-device mutes and
  edge-triggered rules.
- Weather and sun-position services exposed as virtual devices.
- Raspberry Pi and Orange Pi disk images built in CI, alongside the GHCR hub image.
- Catalog-drift CI guard comparing the embedded plugin catalog with the registry.

### Notes

- The version is injected at build time as `MAJOR.MINOR.PATCH+build.<short-sha>`.

[1.0.1]: https://github.com/doimushome/doimus-core/releases/tag/v1.0.1
[1.0.0]: https://github.com/doimushome/doimus-core/releases/tag/v1.0.0
