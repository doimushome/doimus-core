# Changelog

All notable changes to the Doimus hub are documented here.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and this project
adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [0.4.4] - 2026-12-31

### Fixed

- Automation notifications now carry the target device ID so tapping the
  notification body opens the relevant accessory or intelligence panel instead
  of landing on Home. Explicit notify actions use the first button target;
  automatic run notifications use the rule's first device action.

## [0.4.3] - 2026-12-31

### Fixed

- Saving a plugin configuration now replays the device snapshot right behind
  the live config push, so orchestrator plugins that restart their runtime in
  `setConfig()` (Adaptive Thermostat) answer the app's immediate config test
  with their room data instead of an empty device list.

## [0.4.2] - 2026-12-30

### Fixed

- Actionable iOS notifications now carry the action buttons' real titles (up
  to four) and run the tapped button's token instead of showing a single fixed
  Confirm button. The push relay marks actionable iOS pushes `mutable-content`
  so the app's notification service extension can register the matching
  category before the alert is displayed.

## [0.4.1] - 2026-12-30

### Added

- Automation notify actions can carry action buttons. The hub mints a
  single-use token per button, stores the deferred write and sends the buttons
  in the push; tapping one calls `POST /api/v1/push/action`, which burns the
  token before executing so a double tap cannot act twice. Adds the
  "Arm the alarm when you leave" template.
- Plugins can attach up to two action buttons to `api.notify` pushes; tapping
  one calls the plugin's `onAction` through the hub. The action stays internal
  unless the manifest declares it.
- A hub-wide `automation_run_notifications` preference silences automatic
  "automation ran" pushes while keeping explicit notify actions.
- Plugin heap telemetry: the Node runner reports `heap_total`, `external` and
  `array_buffers` to plugin health and Prometheus metrics, and plugin
  processes run with lower V8 semi-space defaults to cut idle footprint.
- Hub-composed notifications and alert-type labels now follow the app's
  language across the nine supported locales (English, Italian, German,
  Spanish, French, Dutch, Russian, Japanese, Chinese). The app reports its
  language when registering its push token and saves it with the push
  preferences; device alerts, alert labels and automatic automation run
  summaries render in that language on the hub.

### Changed

- Automatic run notifications now lead with what the automation did and a
  plain-language trigger, e.g. "Closed 2 blinds · Scheduled" instead of
  "Ran — triggered by schedule".
- A `for_minutes` trigger is edge-gated so repeated updates while the state
  still holds cannot re-arm and send a second push.
- Local AI warmup is deferred until after plugin startup, board timer churn is
  reduced and journald history is persisted in the image.

### Fixed

- Saving a plugin config runs the declared test action immediately after the
  PATCH. Plugins that restart their runtime in `setConfig()` answered that test
  with an empty device mirror (e.g. Adaptive Thermostat reported "No
  thermostats with a target temperature found"). The hub now queues a
  `device_snapshot` right behind `set_config` on the same host FIFO for
  event-subscribed plugins, so the graph is repopulated before the test action
  is delivered.

## [0.3.8] - 2026-12-28

### Changed

- Scheduled automation run notifications no longer print the hub's clock time
  (which could disagree with the phone's local time); they now name the trigger
  instead, e.g. "Ran — triggered by schedule" / "triggered by sunrise".

## [0.3.7] - 2026-12-27

### Fixed

- Weather was fetched in whatever unit `weather_units` configured (`imperial`
  stored Fahrenheit values in state typed as Celsius), so the hub's temperature
  readings and the intelligence services comparing them against Celsius
  thresholds could be wrong. Weather is now always fetched and stored in
  Celsius; the app converts for display using the user's temperature scale.
  The obsolete `units` field was removed from the weather config API.

## [0.3.6] - 2026-12-27

### Fixed

- Plugins whose installed `package.json` declares new permissions keep a stale
  stored set (for example `notifications` added by a plugin updated under an
  older hub) and have those capabilities silently denied. Declared permissions
  are now reconciled from the manifest when a plugin starts, not only on update.

## [0.3.5] - 2026-12-26

### Added

- Plugin UI descriptor (`metadata.ui`): documented `primary` and `invoke: "action"` on
  `button` rows, so transient actions call the plugin action directly instead of writing
  device state and polluting the activity timeline; documented `primary_toggle_gate`,
  which disables the intelligence detail's primary switch until a plugin state condition
  holds and shows a hint naming the next step.

## [0.3.4] - 2026-12-26

### Fixed

- Docker `pids_limit` raised from 512 to 2048 (dev and prod) so the full plugin
  fleet no longer hits the pid ceiling and aborts the hub with
  `pthread_create failed: Resource temporarily unavailable`.

## [0.3.3] - 2026-12-26

### Added

- Plugins can send push notifications through the new `api.notify(title, body, data)`
  (gated by the `notifications` permission), delivered via the hub's push relay;
  tapping the notification opens the device named in `data.deviceId`. Plugin
  permissions declared in `package.json` are now refreshed on update, so a
  capability added by a new version takes effect without reinstalling.
- Automations notify by default when they run (`notify_on_run`, on unless set to
  false): one push per run with its trigger context, `Started`/`Finished` for
  rules with wait actions, and `Failed` on error. Rules that already contain a
  notify or report_state action keep sending their own message only.

## [0.3.2] - 2026-12-25

### Fixed

- Plugins that kept state from before uid isolation (session, token and
  sharing-credential files owned by the hub uid with mode `0600`) started
  without their saved session after the isolation switch: the plugin user
  could not read them, so e.g. doimus-tuya logged "no credential is saved yet"
  and never opened its Device Sharing channel, leaving camera motion and
  snapshots dead. Plugin data permissions are now normalized on start
  (directories `0770` with setgid, files group-readable/writable), matching
  the migration and restore paths.

## [0.3.1] - 2026-12-25

### Fixed

- Sunrise and sunset automations fired roughly 40 minutes late east of
  Greenwich: the sun-position calculation applied the longitude offset 15× too
  small (4 minutes per longitude-hour instead of 4 minutes per degree). The
  weather sensor's `sun_altitude`, `sun_azimuth` and `is_daytime` state were off
  by the same amount.
- OAuth plugin sign-in now sends the original `redirect_uri` on the token
  exchange and supports opt-in PKCE (`doimus.oauth.pkce`), so providers such as
  Bold complete the authorization-code flow and public clients work without a
  client secret.

## [0.3.0] - 2026-12-25

### Added

- Automation rules gain three new capabilities: a device-state trigger can hold
  for `for_minutes` before firing, a rule can carry a `cooldown_minutes` window
  that suppresses re-firing, and notify title/body accept `{{device}}`,
  `{{key}}`, `{{value}}`, `{{time}}` and `{{rule}}` placeholders filled from the
  trigger. Three new built-in templates use them: Door left open while away,
  Lock left unlocked, and Doorbell while away.
- The energy overview now includes the current billing period: spent and
  forecast cost, monthly budget status and remainder, solar self-consumption,
  and today's top consuming device. The energy config adds `monthly_budget` and
  `billing_start_day` (1–28). These replace the retired Energy Advisor.
- The flashed image now expands its root partition to fill the SD card on first
  boot (`doimus-expand-rootfs.service`): it moves the DOIMUS config partition
  to the end of the card, grows root up to it and reboots once, then runs
  `resize2fs` online. A 64 GB card is no longer limited to the 4 GB image
  partition.
- The hub updater prunes hub images no container uses before pulling a new
  version and after a successful update, so upgrades no longer leave the
  previous image behind until the card fills up.

### Changed

- Retired three overlapping intelligences: Access Watch (door/lock alerts now
  covered by automation templates), Energy Advisor (folded into the hub energy
  overview) and Thermal Comfort (folded into Air Quality). The embedded plugin
  catalog is synced to the 58-plugin registry.

## [0.2.7] - 2026-12-25

### Fixed

- The update check no longer reports a host updater `done`/`failed` outcome
  older than 15 minutes, and passes its `updated_at` through; previously an old
  persisted result made the app show a stale "Updated to version …" success
  long after the update had finished. `GET /system/update/check?refresh=1` now
  bypasses the cached release lookup so the app's "Check again" actually checks.

## [0.2.6] - 2026-12-25

### Added

- Hub system info now reports the data filesystem's disk usage
  (`disk_total_mb`, `disk_used_mb`, `disk_free_mb`), raises a `Low disk space`
  health issue above 90% used, and both the mobile Hub details screen and the
  dashboard status card display it.

## [0.2.5] - 2026-12-24

### Changed

- The embedded plugin catalog fallback (`catalog.json`) is re-synced from the
  curated registry — it had drifted (missing the newest plugins) — and now
  carries the `intelligence` tags used by the mobile app's intelligence picker.

## [0.2.4] - 2026-12-24

### Added

- A `web_login` setup field can now finish on a vendor web page: when its status
  action returns an `http(s)` address in `qr` (for example an OAuth
  device-authorization page), the hosted setup page shows it as a tappable link
  while it waits. Submitting the credential form now also moves to the waiting
  view, and a new start clears the previous address. Non-URL QR payloads keep
  the existing app-link QR flow.

## [0.2.3] - 2026-12-24

### Fixed

- A device now belongs to its installed plugin, not to a running sandbox.
  Disabling, stopping or erroring a plugin no longer deletes its devices as
  orphans; only uninstalling the plugin removes them (explicitly, in `Remove`).
- Changing a plugin's config (the live-push-failed restart path) no longer
  deletes all of the plugin's devices before restarting it.
- The stale-device sweeps (boot and post-update) now run only for a plugin that
  has mentioned at least one device in the current session, and the post-update
  sweep retries a few registration windows instead of deleting devices of a
  plugin that is simply slow to discover — so a plugin's timeline, samples,
  energy history and automations are not destroyed by its startup timing.
- Room assignments are restored from `device_room_memory` on every
  registration (also when the device row still exists with an empty room), and
  they survive a plugin reinstall, which mints a new plugin id: the old owner is
  gone, so the replacement plugin gets the user's rooms back.

## [0.2.2] - 2026-12-23

### Fixed

- Plugin updates no longer corrupt the plugin id while the update runs in the
  background. The request's id is now copied before the goroutine starts, so an
  update can no longer fail with "plugin was removed during update" after a
  long `npm install` and leave the plugin stuck on `installing`.
- A plugin update that fails early now clears the `installing` status instead
  of leaving the plugin stuck until a hub restart.

## [0.2.1] - 2026-12-23

### Fixed

- Plugin orchestrators now receive live state updates for hub-owned virtual
  devices such as `people-at-home` and the weather sensors, instead of only the
  startup snapshot, so processors can react to presence and weather changes.

## [0.2.0] - 2026-12-23

### Fixed

- Plugin updates no longer delete the plugin's devices. The updated version
  re-registers the same device ids in place, so an update now keeps each
  device's state, room, timeline, samples and energy history. Only devices the
  updated plugin never re-registers are still removed, after the registration
  window, as stale.

## [0.1.7] - 2026-12-22

### Added

- Alert classification for the away-only notification filter: doorbell, door/window
  and door-unlock alerts (`doorbell`, `contact`, `locked`) still notify while somebody
  is home, while motion and the rest stay silent. The alert catalog exposes
  `while_home` so the app marks them.

## [0.1.6] - 2026-12-22

### Fixed

- Disconnecting from a hub now unregisters the phone's push token, so the old
  hub cannot keep notifying it and another hub can claim the token.
- Migration backups and restored migration archives no longer carry the push
  relay enrollment identity; a restored hub re-enrolls fresh while keeping its
  preferences, rules and recovery secret.

### Changed

- Declare `github.com/fasthttp/websocket` directly in the Go module metadata.

## [0.1.5] - 2026-12-21

### Added

- Plugin-hosted web UIs: a plugin manifest can declare a loopback `web` port
  (optionally configurable through `port_field`), and the hub proxies it on its
  own port under `/web/<package>/` (including WebSocket upgrades) without
  publishing another port.

### Changed

- Internal cleanup of the core scheduled-backup scheduler and stored-secret
  handling; no behavior change.

## [0.1.4] - 2026-12-21

### Added

- Core-native scheduled backups: daily/weekly/monthly schedules at a local
  time, safe or migration archives, optional passphrase encryption, streaming
  uploads to S3-compatible storage or WebDAV, retention pruning, destination
  testing, and last/next run status. Configuration and credentials stay
  encrypted in `hub_config`, archives are staged in the hub data directory
  (owner-only, outside plugin data), and no plugin permission or plugin API is
  required. New endpoints under `/api/v1/system/backup/schedule`
  (`GET`/`PUT`, `POST /run`, `POST /test`).

## [0.1.3] - 2026-12-21

### Added

- App-driven hub updates: the Hub updates screen installs the available
  release instead of only restarting the hub. `POST /api/v1/system/update/apply`
  writes an update-requested flag; a host-side systemd watcher
  (`doimus-update.path` / `doimus-update.timer`, installed by the board image
  and the Linux installer) pulls the requested image, recreates the compose
  stack, waits for the hub healthcheck, and rolls back if the new version
  never becomes healthy. Progress is reported back through
  `/api/v1/system/update/check`. No SSH needed.

## [0.1.2] - 2026-12-21

### Fixed

- Backups now include the sources of local (dev) plugins. A local install links
  each plugin's top-level entries (`src/`, `lib/`, …) to the host repo, and the
  archive walker emitted an empty directory entry for those symlinked
  directories instead of descending into them. Restoring such an archive lost
  every file under them, leaving plugins failing at load with
  `Cannot find module`.
- Restoring a migration backup no longer replaces the restoring hub's
  `jwt_secret` and `pin_hash`. Only the archive's `server.secret` is adopted
  (required to decrypt the restored database), so the phone that issued the
  restore stays signed in and `pairing-pin.txt` on disk still matches the
  stored hash. Previously the PIN was silently replaced by the source hub's
  hash while the file kept showing the old code, locking the app out.
- A plugin that fails to start now reports the runner's actual error (e.g. the
  missing module) in its status and health issue instead of only
  "plugin failed to start".
- Plugin config responses now also redact credential-named fields the schema
  does not declare (legacy keys left behind after a plugin's config rework),
  and redaction still applies when no schema is available. Safe backups now
  also blank the legacy plaintext `server.pin` field.
- Plugin directories with no registered plugin row (e.g. carried over by a
  restore) are removed at startup, so they no longer linger in the install dir
  and every subsequent backup.

## [0.1.1] - 2026-12-21

### Fixed

- Freshly flashed boards now start the hub reliably. The CI image build bakes
  the arm64 hub container into the disk image (`dist/doimus-core.tar`, required
  by both the Makefile and `image-builder/build.sh`), and
  `doimus-docker.service` waits (bounded, 60 s) for NTP synchronization before
  running `docker compose up -d` — the board has no RTC and boots with a stale
  fake-hwclock timestamp, so the first ghcr pull raced NTP and failed TLS with
  "certificate is not yet valid". `docker compose up` is retried up to 5 times,
  `systemd-timesyncd` retries every 5 s once Wi-Fi is up, and the baked
  fake-hwclock is seeded with the image build time.

## [0.1.0] - 2026-12-21

First public release.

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
- Forwarded device commands carry a `command_id`; the runner replies with `command_result`.
  Rejections, 30 s timeouts and undeliverable commands (sandbox down or write buffer full) are
  logged as warnings/errors instead of silently dropped, and counted in
  `GET /api/v1/plugins/:id/health` (`commands_sent`, `commands_failed`, `last_command_error`).
  Automation `set_device` actions stay fire-and-forget so a slow cloud plugin cannot stall a rule.
- `GET /api/v1/system/health` stays 200/`ok` but now includes `plugins_error` and
  `plugins_installing`; `/metrics` adds `doimus_plugin_status`, `doimus_plugin_restart_count` and
  `doimus_plugin_commands_failed_total`.
- `npm install`/`npm ci` during plugin install, update and rollback now has a 5-minute timeout.
- Per-plugin CPU usage is sampled every 30 s on Linux (from `/proc/<pid>/stat`) and exposed as
  `cpu_percent` in plugin health and `doimus_plugin_cpu_percent` in `/metrics`.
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
- A locally developed plugin no longer resolves its dependencies against the host's
  `node_modules`. The dev stack bind-mounts the workspace into the container, and Node resolves a
  plugin's `require` from the real path of the file that asks — so an `npm install` or a repo
  recreate on the host took the running plugin down with it. A local plugin's directory is now
  owned by the container: the source is symlinked to the host so an edit is still live, the
  dependency tree is installed here, and the sandbox runs plugins with `--preserve-symlinks` so
  the resolution stays inside that directory.

[0.4.4]: https://github.com/doimushome/doimus-core/releases/tag/v0.4.4
[0.4.3]: https://github.com/doimushome/doimus-core/releases/tag/v0.4.3
[0.4.2]: https://github.com/doimushome/doimus-core/releases/tag/v0.4.2
[0.4.1]: https://github.com/doimushome/doimus-core/releases/tag/v0.4.1
[0.3.8]: https://github.com/doimushome/doimus-core/releases/tag/v0.3.8
[0.3.7]: https://github.com/doimushome/doimus-core/releases/tag/v0.3.7
[0.3.6]: https://github.com/doimushome/doimus-core/releases/tag/v0.3.6
[0.3.5]: https://github.com/doimushome/doimus-core/releases/tag/v0.3.5
[0.3.4]: https://github.com/doimushome/doimus-core/releases/tag/v0.3.4
[0.3.3]: https://github.com/doimushome/doimus-core/releases/tag/v0.3.3
[0.3.2]: https://github.com/doimushome/doimus-core/releases/tag/v0.3.2
[0.3.1]: https://github.com/doimushome/doimus-core/releases/tag/v0.3.1
[0.2.7]: https://github.com/doimushome/doimus-core/releases/tag/v0.2.7
[0.2.6]: https://github.com/doimushome/doimus-core/releases/tag/v0.2.6
[0.2.5]: https://github.com/doimushome/doimus-core/releases/tag/v0.2.5
[0.2.4]: https://github.com/doimushome/doimus-core/releases/tag/v0.2.4
[0.2.3]: https://github.com/doimushome/doimus-core/releases/tag/v0.2.3
[0.2.2]: https://github.com/doimushome/doimus-core/releases/tag/v0.2.2
[0.2.1]: https://github.com/doimushome/doimus-core/releases/tag/v0.2.1
[0.2.0]: https://github.com/doimushome/doimus-core/releases/tag/v0.2.0
[0.1.7]: https://github.com/doimushome/doimus-core/releases/tag/v0.1.7
[0.1.3]: https://github.com/doimushome/doimus-core/releases/tag/v0.1.3
[0.1.2]: https://github.com/doimushome/doimus-core/releases/tag/v0.1.2
[0.1.1]: https://github.com/doimushome/doimus-core/releases/tag/v0.1.1
[0.1.0]: https://github.com/doimushome/doimus-core/releases/tag/v0.1.0
