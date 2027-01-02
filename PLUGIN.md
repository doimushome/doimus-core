# Doimus — Plugin Development Guide

A comprehensive guide for agents to build native Doimus plugins.

**Quick navigation**: §1 Native SDK | §2 Runtime internals | §3 Config schema

> **Building a plugin?** Start with the
> [`doimus-skill`](https://github.com/doimushome/doimus-skill) skills — `create-plugin`
> (scaffold + full API), `plugin-recipes` (transport recipes), `plugin-test-and-ship`,
> `plugin-troubleshooting`. This file is the runtime reference.

---

## Quick Start

### At a Glance

| Metric | Native plugin |
|---|---|
| Runtime | runner-native.js (~510 lines) |
| Memory per sandbox | ~40 MB RSS / ~9.5 MB PSS idle, before the plugin's own deps |
| Startup | 30-80 ms, plus the plugin's own `require` cost |
| Dependencies | Hardware client only |

That ~9.5 MB PSS is the floor for an *empty* process. A plugin adds the cost of
whatever it `require`s at module load, which can dwarf the floor — so require heavy
SDKs inside `start()`, not at the top of the file. Measured examples: a plugin that
eagerly loads a large SDK (e.g. `ring-client-api`) reaches ~120 MB RSS / ~77 MB PSS,
while one whose heavy deps load lazily stays near the floor.

---

## 1. Native Plugin SDK

### 1.1 Entry Point

Every plugin exports `start`, `setConfig` and `stop`:

```javascript
module.exports = {
  start(config, api) {
    // config = user-provided settings from config.schema.json
    // api = plugin API object (see §1.2)
  },
  setConfig(config) {
    // Re-apply settings after the hub pushes an updated config (set_config)
  },
  stop() {
    // Cleanup connections, intervals, timers
  },
};
```

The runtime calls `start(config, api)` with a parsed JSON config object. `setConfig(config)` is called whenever the hub pushes an updated config to a running plugin (the `set_config` message); it is optional but every real plugin implements it. `stop()` is called on plugin removal or hub restart.

### 1.2 Project Structure

```
doimus-foo/
├── .gitignore            ← ignore node_modules/, *.log, .env
├── package.json          ← name, version, main, dependencies
├── index.js              ← entry point (module.exports.start/setConfig/stop)
└── config.schema.json    ← UI form definition (required)
```

**`.gitignore`** — Every plugin should include a `.gitignore` to keep the repo clean:

```gitignore
node_modules/
*.log
.env
```

**package.json**:

```json
{
  "name": "doimus-foo",
  "version": "1.0.0",
  "license": "MIT",
  "main": "index.js",
  "doimus": {
    "type": "native"
  },
  "dependencies": {
    "some-hardware-client": "^2.0.0"
  }
}
```

- `"doimus": { "type": "native" }` is a **convention marker**: the hub does not read
  this key, and there is only one (native) runtime — there is no auto-detection to
  switch to. Keep it for consistency with the registry and the other plugin repos.
- The `doimus` block also carries `permissions` (§1.3.1), `host` (§1.3.2), `oauth`,
  `setup` (first-run account linking) and `web` (a plugin-hosted web UI). Those are
  read by the hub.
- **`web`** declares a plugin web server the hub proxies on its own port:

  ```json
  "doimus": {
    "type": "native",
    "web": { "port": 8790, "port_field": "port" }
  }
  ```

  The hub serves the UI at `http://<hub>:8765/web/<package>/` (WebSocket upgrades at
  `/web/<package>/ws`) and forwards to `127.0.0.1:<port>` inside the hub host. The
  plugin should listen on `127.0.0.1`. No host port mapping is required, so install and
  proxy exposure are automatic on every deployment (including Docker bridge networks and
  TLS reverse proxies). `port` is the default; when `port_field` names a config field,
  the hub uses the current plugin config value instead, so changing the port in plugin
  settings is followed automatically after the plugin restarts. The route is public;
  the plugin authenticates its own UI. Forwarded requests include `X-Forwarded-Prefix:
  /web/<package>` (use it for cookie `Path` and base-path handling), `X-Forwarded-Host`
  and `X-Forwarded-Proto`; the original `Host` and `Origin` are preserved for
  same-origin checks.
- Naming: use unscoped `doimus-<name>`. The hub uses the package name as the install
  directory, so a scoped name like `@doimus/ring` works for npm but is **not** a valid
  registry `id` — the registry requires `^[a-z0-9][a-z0-9-]*$`.
- **Versioning**: New plugins should start at `"version": "1.0.0"`, and the value must
  be valid semver (plugin CI enforces it). There are no tags or releases to cut: a push
  to the default branch is the release, and the hub detects updates by comparing the
  installed commit with the remote `HEAD` (`GET /api/v1/plugins/updates`) rather than
  by version string.

### 1.3 The API Object

Passed as second argument to `start(config, api)`:

```javascript
const api = {
  // --- Devices ---------------------------------------------------------
  registerDevice({ id, name, type, capabilities, state, metadata }), // upsert; once per device in start()
  updateDeviceState(deviceId, { key: value }),                       // device → hub

  // --- Handlers (each returns a disposer; call it in stop()) ------------
  onCommand((deviceId, key, value) => {}),        // app command → hardware
  onAction((action, params) => result),           // hub action (setup flows); may be async
  onDeviceEvent(({ deviceId, sourcePluginId, name, type, capabilities, state }) => {}), // after subscribeDeviceEvents()
  onDeviceSnapshot((devices) => {}),              // full graph, delivered once after subscribeDeviceEvents()

  // --- Cross-device events (orchestration; requires devices:read) -------
  subscribeDeviceEvents(),                        // opt in to event broadcasts + the snapshot
  setDeviceValue(deviceId, key, value),           // command a FOREIGN device (devices:write); the hub mirrors the value, rate-limits, and forwards the actuation to the owning plugin

  // --- Config & tokens -------------------------------------------------
  getConfig(),          // → current config object (includes an injected hub_id)
  getOAuthToken(),      // → { access_token, refresh_token, token_type, expires_at } | null

  // --- Media (require the "camera" permission) -------------------------
  sendMjpegFrame(deviceId, cameraId, jpegBuffer),   // ≤ 512 KB, Buffer/ArrayBuffer only
  updateDeviceImage(deviceId, key, imageBuffer, mime),
  sendWebrtcSignaling(deviceId, data),

  // --- Notifications (require the "notifications" permission) -----------
  notify(title, body, data, options), // push to the user's phone; data: { deviceId } opens that device

  // --- Diagnostics -----------------------------------------------------
  reportWarning(code, message),   // structured health warning, surfaced in the app

  // --- Logging (callable, and also an object with named methods) --------
  log("info", "message"),
  log.debug("msg"), log.info("msg"), log.warn("msg"), log.error("msg"), log.log("msg"),
};
```

**Notes**

- `getConfig()` returns the config **plus an injected `hub_id`** — a stable hub
  identifier the hub adds to the runtime copy at start. It is not persisted and never
  appears in `config.schema.json`.
- There is **no** storage, timer, HTTP or TTS/STT helper on `api`. Plugins use Node
  builtins; for durable data, write under `process.env.DOIMUS_DATA` (default
  `~/.doimus`), never `/tmp`.
- Handlers are **single-slot**: a new `onCommand`/`onAction`/`onDeviceEvent` replaces
  the previous one. Call the returned disposer in `stop()` so a torn-down plugin stops
  receiving calls.
- `notify(title, body, data, options)` — optional `options.actions` adds up to two
  interactive buttons on the push: `[{ title, action, params?, ttlSeconds? }]`. Tapping a
  button calls the plugin's `onAction(action, params)` through the hub (the app posts the
  button's one-shot token to `POST /api/v1/push/action`). The hub mints and stores every
  token server-side; a token is single-use and expires after `ttlSeconds` (default 1 h,
  capped at 24 h). Actions used only by a notification stay internal — do not declare
  them in the manifest unless they should also appear as a user-facing card/button.

**Important**: `api.log` is both a function AND an object with named methods. Plugins using either convention work.

### 1.3.1 Permissions

A plugin may declare the capabilities it needs in the `doimus` block of its
`package.json`:

```json
{
  "doimus": {
    "type": "native",
    "permissions": ["camera", "notifications"]
  }
}
```

**Allowlist**: `voice`, `notifications`, `location`, `camera`, `storage`,
`devices:read`, `devices:write`, `devices:virtual`. Unknown permissions are
rejected at install time.

**Runtime enforcement**: a plugin that declares **no** `permissions` is treated as
a legacy plugin and is **unrestricted**. A plugin that declares permissions is
**scoped to exactly those** — calling an API outside its scope is denied and
reported to the hub as a `permission_denied` warning. Enforcement runs on the
Go side of the sandbox boundary (in `Sandbox.handleMessage` and the manager);
the runner-side check is the same rule reported more friendly, not the
security control.

| Capability | Gates |
|---|---|
| `camera` | `api.sendMjpegFrame`, `api.updateDeviceImage`, `api.sendWebrtcSignaling` |
| `notifications` | `api.notify` — push a notification to the user's phone |
| `voice`, `location`, `storage` | Reserved — no API is gated by these yet |
| `devices:read` | `api.subscribeDeviceEvents` (and the snapshot + event fan-out it enables) |
| `devices:write` | `api.setDeviceValue` (commands to foreign devices) and `updateDeviceState` aimed at a device the plugin does not own |
| `devices:virtual` | `api.registerDevice({ …, metadata: { virtual: true } })` |

Declare every capability you use; omitting the block is a legacy escape hatch, not
a recommendation.

#### Orchestration permissions

The three `devices:*` keys are what let a plugin be a **processing layer over
the accessories other plugins own** — adaptive lighting commanding lights, a
thermostat controller tuning TRVs, a scheduler shuffling a battery — without
registering a new abstraction or a new kind of process. The plugin model is
the orchestration model:

- `devices:read` gives a complete, live mirror of the hub's device graph: the
  `device_snapshot` delivered when subscribing, then `device_event` for every
  change by any plugin.
- `devices:write` lets the plugin command foreign devices with
  `api.setDeviceValue`. The hub mirrors the value into the device's state (so
  the app never shows a stale tile), forwards the actuation to the owning
  plugin's normal `onCommand` handler, and rate-limits cross-plugin writes —
  a legitimate 1 Hz control loop fits easily; a runaway loop is throttled and
  logged rather than thrashing the hub.
- `devices:virtual` lets the plugin publish computed devices — a status card
  the app shows and automations trigger on, and (because plugin-owned virtual
  devices receive commands like any device) an on/off switch living in the
  app.

Two invariants protect the same grant from being misused, and they apply to
**every** plugin, legacy included: device ids are not claimable (§2.8 — a
running owner's or the hub's id is refused), and virtual registrations are
subject to the same id rules as hardware ones, with the plugin lifecycle
deleting a plugin's devices (virtual included) on removal.

`doimus-adaptive-lighting` is the reference implementation of the pattern —
mirror, evaluate on an interval, command with last-issued bookkeeping, and
skip what a human overrode.

For the definition, the scope boundary against device plugins and automations,
and a worked example, see [docs/intelligence.md](docs/intelligence.md).

**Keys in, objects out**: `package.json` declares bare keys, and so does the
`start` message the sandbox sends to the runner (enforcement is key-based). The
REST and WebSocket APIs instead expose each permission as an object, resolved from
the hub's allowlist, so a client has the text it needs to ask the user:

```json
"permissions": [
  {
    "key": "voice",
    "label": "Microphone",
    "description": "Record audio to answer voice commands.",
    "required": false,
    "os_permission": "android.permission.RECORD_AUDIO"
  }
]
```

An empty set always encodes as `[]`, never `null` — clients decode a whole plugin
list in one pass, so a null would discard every plugin rather than one field.

### 1.3.2 One process per plugin

The hub runs **one Node process per plugin**. A process costs ~9 MiB PSS before
the plugin does anything, so a plugin that only polls an API and publishes sensors
pays that floor for very little work — but the process also isolates the plugin:
a crash takes down exactly one plugin, and `node_heap_mb` caps that plugin alone.

**Seeing the cost.** Each runner reports its process memory every 30 s. Read it per
plugin at `GET /api/v1/plugins/:id/health` (`memory_rss_bytes`,
`memory_heap_used_bytes`, and `host_plugins` naming the plugin the process runs),
or across the fleet in Prometheus format at `/metrics`
(`doimus_plugin_process_rss_bytes{plugins="..."}`).

### 1.4 Device Types

The canonical list is `registry.AllDeviceTypes` in
`backend/internal/registry/device.go`. The table below mirrors it and is checked
by a registry test.

| Type | Description | Common capabilities |
|---|---|---|
| `light` | Smart bulb, LED strip | `on`, `brightness`, `color_temp`, `hue`, `saturation` |
| `switch` | Relay, smart switch | `on` |
| `sensor` | Any sensor type | `motion`, `contact`, `temperature`, `humidity`, `battery`, `battery_low`, `leak`, `smoke`, `gas`, `occupancy` |
| `lock` | Smart lock | `locked` |
| `thermostat` | Thermostat, heat-only room heater | `temperature`, `target_temp`, `heating_state`, `heating_mode` |
| `air_conditioner` | Reversible air conditioner / heat pump that can both cool and heat | `on`, `temperature`, `target_temp`, `mode`, `heating_state`, `heating_mode` |
| `camera` | Security camera | `video`, `motion`, `p2p_start`, `battery` |
| `doorbell` | Doorbell | `video`, `doorbell`, `unlock`, `battery` |
| `fan` | Ceiling fan, ventilation fan | `on`, `active`, `rotation_speed` |
| `blind` | Motorized blinds, curtains | `position` (0=closed, 100=open) |
| `outlet` | Smart plug, power strip | `on`, `outlet_in_use`, `power`, `voltage`, `current`, `energy` |
| `car_charger` | EV charger / wallbox | `on`, `online`, `outlet_in_use`, `connector_status`, `power`, `voltage`, `current`, `energy` |
| `meter` | Utility meter (electricity, gas, water) | Electricity: `energy`, `tariff_price_per_kwh`; water: `water_volume`; gas: `gas_volume`, `gas_energy` |
| `speaker` | Smart speaker / media player | `on`, `volume`, `mute`, `track` |
| `bridge` | IR / protocol bridge for sub-devices | `on`, `online` |
| `water_heater` | Boiler, water heater | `temperature`, `target_temp`, `heating_state`, `boost` |
| `vacuum` | Robot vacuum, robot window cleaner | `on`, `battery`, `battery_low`, `state`, `room` |
| `alarm_panel` | Alarm panel, keypad, base station | `mode`, `active`, `battery` |
| `air_purifier` | Air purifier | `on`, `active`, `rotation_speed`, `filter_life` |
| `air_quality` | Air quality monitor | `pm25`, `co2`, `tvoc`, `aqi` |
| `humidifier` | Humidifier, diffuser | `on`, `humidity`, `target_humidity` |
| `garage_door` | Garage door opener | `on`, `position`, `contact` |
| `valve` | Water / irrigation valve | `on`, `valve_position` |
| `siren` | Siren, chime | `on` or `active` |
| `appliance` | Washer, dryer, oven, refrigerator, dishwasher | `state`, `power`, `energy`, `child_lock` |
| `presence_sensor` | Presence / occupancy sensor | `occupancy`, `battery`, `rssi`, `presence_feeder` |
| `weather_station` | Outdoor weather station | `temperature`, `humidity`, `pressure`, `wind_speed`, `rainfall` |
| `ai_assistant` | Voice assistant | `on`, `voice`, `response` |

A plugin that tracks identified people (BLE, LAN, router device-list feeders)
declares the `presence_feeder` capability alongside `occupancy` on its
per-person devices, plus a stable `person_id` metadata key shared across
feeders for the same person. The hub's `people-at-home` aggregate counts only
presence feeders — a generic PIR/motion occupancy sensor declares `occupancy`
without `presence_feeder` and must not inflate the household count. Pre-marker
feeders (carrying `person_id`, or BLE's `rssi`) keep counting for backward
compatibility.

Use `air_conditioner` for a unit that can both cool and heat; the app renders its
controls and status with the active mode (heating vs cooling) in mind. Keep
`thermostat` for heat-only *room* devices and use `water_heater` for boilers and
tanks. The newer classes render with the generic card/hero until dedicated UI
ships, so plugins for those devices should keep publishing a `metadata.ui`
descriptor for their rich controls.

**`type` is not validated.** Any string is accepted by the hub, but the mobile app
coerces an unrecognised type to `sensor` — so a misspelled type (`themostat`) silently
renders the wrong screen. Third-party plugins may also declare their own strings;
`AllDeviceTypes` is the vocabulary the hub, app and this table share, not a gate on
registration.

**Camera streaming is implemented, not deferred.** A plugin registers
`type: "camera"`/`"doorbell"` with the `video` capability, publishes snapshots via
`updateDeviceImage` under `snapshot_latest` / `snapshot_live` (which the app renders
off `frame_updated` / `live_frame`), pushes frames through `sendMjpegFrame`, and
relays live view with `sendWebrtcSignaling`. Frame/image payloads are capped at
512 KB. See §1.11 for the UI descriptor and the live-view command contract.

### 1.5 State Keys Reference

| Key | Type | Description |
|---|---|---|
| `on` | boolean | Generic on/off |
| `brightness` | number (0-100) | Brightness level |
| `color_temp` | number (K) | Color temperature in Kelvin (2700-6500) |
| `hue` | number (0-360) | Hue value |
| `saturation` | number (0-100) | Saturation level |
| `temperature` | number (°C) | Current temperature reading |
| `humidity` | number (%) | Current humidity reading |
| `motion` | boolean | Motion detected |
| `contact` | boolean | Contact open (true) / closed (false) |
| `locked` | boolean | Lock is engaged |
| `position` | number (0-100) | Blind position (0=closed, 100=open) |
| `battery` | number (%) | Battery level |
| `battery_low` | boolean | Battery below threshold |
| `leak` | boolean | Water leak detected |
| `smoke` | boolean | Smoke detected |
| `gas` | boolean | Gas detected |
| `power` | number (W) | Current power consumption |
| `voltage` | number (V) | Current voltage |
| `current` | number (A) | Current amperage |
| `energy` | number (kWh) | **Cumulative electricity** energy counter (register). Deltas between readings drive per-month kWh totals in the hub; never reset this counter between restarts |
| `tariff_price_per_kwh` | number (currency/kWh) | *Optional.* Device-specific electricity tariff used by the app to compute consumption costs. When absent, costs fall back to the hub-wide "Energy Tariff" config. Only meaningful alongside `energy` |
| `water_volume` | number (m³) | **Cumulative water** volume register. Deltas are stored in the commodity-aware water series, never in the electricity/kWh series |
| `gas_volume` | number (m³) | **Cumulative gas** volume register |
| `gas_energy` | number (kWh) | **Cumulative gas energy** register when the supplier reports thermal kWh in addition to volume |
| `target_temp` | number (°C) | Target thermostat temperature |
| `heating_state` | number | 0=off, 1=heating, 2=cooling |
| `heating_mode` | number | 0=off, 1=heat, 2=cool, 3=auto |
| `outlet_in_use` | boolean | Something plugged in |
| `active` | boolean | Generic active state |
| `occupancy` | boolean | Room occupied |
| `mode` | string or number | Operating mode (e.g. "auto", "manual", "holiday"); AC plugins use the numeric codes 1=fan, 2=heat, 3=cool, 6=auto, 7=dry |
| `rotation_speed` | number | Fan/vent speed |
| `child_lock` | boolean | Child lock enabled |
| `countdown` | number | Timer countdown in minutes |
| `online` | boolean | Device reachable |
| `doorbell` | boolean | Doorbell rang (event) |
| `heating` | boolean | Heating element active |
| `cooling` | boolean | Cooling element active |

The following keys are used by specific device types (see §1.4) but may also be
reported by other plugins:

| Key | Type | Description |
|---|---|---|
| `aqi` | number | Air quality index |
| `boost` | boolean | Boost mode active |
| `co2` | number (ppm) | CO₂ concentration |
| `connector_status` | string | EV charger connector status |
| `filter_life` | number (%) | Air purifier filter life remaining |
| `mute` | boolean | Audio mute |
| `p2p_start` | boolean | P2P streaming started |
| `pm25` | number (µg/m³) | PM2.5 particulate matter |
| `pressure` | number (hPa) | Atmospheric pressure |
| `rainfall` | number (mm) | Rainfall amount |
| `response` | string | Generic response/status text |
| `room` | string | Room identifier for the device |
| `rssi` | number (dBm) | Wi-Fi signal strength |
| `state` | string | Generic state string |
| `target_humidity` | number (%) | Target humidity level |
| `track` | string | Media track name |
| `tvoc` | number (ppb) | Total volatile organic compounds |
| `unlock` | boolean | Unlock command (one-shot) |
| `valve_position` | number (0-100) | Valve position percentage |
| `video` | boolean | Video stream available |
| `voice` | boolean | Voice control enabled |
| `volume` | number (0-100) | Audio volume level |
| `wind_speed` | number (m/s) | Wind speed |

`heating_state` on a heat-only `thermostat` has a special timeline mapping; see §1.12. It stays a tri-state value in device state.

**Electricity meters** (utility meters, whole-home monitors): register a `meter` device with the `energy` capability and push the **cumulative** counter under the `energy` state key. The app renders a monthly consumption summary (this-month cost + kWh, a daily-usage bar chart, and monthly history bars) for any `meter` device. (For backwards compatibility the app also recognizes the legacy pattern of a `sensor` device with `energy` and no live `power`/`current`/`voltage`.) The hub computes per-day and per-month kWh from `energy` deltas and exposes them via `GET /api/v1/devices/:id/energy/daily` and `GET /api/v1/devices/:id/energy/monthly`. Optionally report `tariff_price_per_kwh` to override the hub-wide tariff for cost display on that device.

**Water and gas meters** use separate commodity-aware series. Register a `meter` device with `water_volume`, `gas_volume`, and/or `gas_energy` capabilities, set `metadata.commodity` to `water` or `gas`, and push the **cumulative** register under the matching state key. The hub applies the same baseline/reset/delta rules but stores the result separately from electricity. Read it through:

- `GET /api/v1/devices/:id/usage/daily?commodity=water&metric=volume&year=2027&month=1`
- `GET /api/v1/devices/:id/usage/monthly?commodity=gas&metric=volume&limit=24`

Do **not** publish water or gas volume under `energy`; the electricity pipeline treats that key as kWh and would mix commodities in the energy overview.

Not every household has a live water or gas meter. A shared building water meter billed yearly, a manual reading, or a supplier bill should be represented as an explicit bounded period rather than as a daily delta. Store these with `POST /api/v1/devices/:id/usage/periods`:

```json
{
  "commodity": "water",
  "metric": "volume",
  "start_date": "2026-01-01",
  "end_date": "2026-12-31",
  "usage": 123.4,
  "cost": 184.32,
  "currency": "EUR",
  "source": "yearly-bill",
  "label": "Shared building allocation"
}
```

List periods with `GET /api/v1/devices/:id/usage/periods?commodity=water`. Periods are billing/allocation records; the hub does not spread their total across fake days. Plugins and clients may use `metadata.billing_mode` values `metered`, `manual`, `shared`, or `included` to distinguish continuous smart meters, occasional readings, shared allocations, and services included in rent or a building fee. A virtual utility device is valid for a shared service even when no physical meter belongs to the home.

**Capabilities are the write allowlist.** `POST /api/v1/devices/:id/set` rejects any
key not present in that device's `capabilities` with `unknown state key`. Writable keys
in a `metadata.ui` descriptor must therefore be declared in `capabilities` and handled
in `onCommand`. A plugin's own `updateDeviceState` for **its own** devices is not
capability-checked (the plugin owns those keys); writing a **foreign** device's state —
by any plugin — requires `devices:write` (§1.3.1), and `api.setDeviceValue` additionally
actuates the hardware through the owner.

**Reserved state keys.** Two underscore-prefixed keys are consumed by the hub and are
the only ones not stripped on ingest: `_capture_id` attaches an image to a motion
timeline entry, and `_remove_state` (an array of keys) deletes state keys from the
device. Every other `_`-prefixed key, `null` values, empty-string keys, and the noise
set (`manufacturer`, `model`, `name`, `serialnumber`, `serial_number`, `serial`,
`firmware`, `firmwarerevision`, `statusactive`) are dropped on ingest — put identity
in `metadata`, not `state`.

**Icon hints**: plugins may pass `metadata: { icon: "<name>" }` at `registerDevice` time to suggest a Material icon. The app maps known names (e.g. `electric`/`bolt`/`power`, `light`, `switch`, `thermostat`, `camera`, `lock`, `fan`, `blind`, `outlet`, `sensor`, `water`/`leak`, `recycling`); unknown hints fall back to the type/state-based icon.

### 1.6 Device ID Rules

**Every device ID must be stable across plugin restarts.**

```javascript
// ✅ GOOD — derived from hardware identifiers
function makeDeviceId(device) {
  if (device.serial) return `device-${device.serial}`;
  if (device.mac)    return `device-${device.mac.replace(/:/g, "")}`;
  // Stable fallback: hash of name + serial
  const hash = require("crypto").createHash("sha256")
    .update(device.name + (device.serial || ""))
    .digest("hex")
    .slice(0, 16);
  return `device-${hash}`;
}

// ❌ BAD — changes every restart
const id = `device-${Math.random()}`;
const id = `device-${Date.now()}`;
const id = `device-${crypto.randomUUID()}`;
```

### 1.7 Lifecycle Patterns

#### Polling (simple devices)

```javascript
module.exports = {
  start(config, api) {
    const client = new HardwareClient(config.ip);
    const deviceId = `device-${config.serial || config.mac || "unknown"}`;

    api.registerDevice({
      id: deviceId,
      name: config.name,
      type: "switch",
      capabilities: ["on"],
      state: { on: false },
    });

    // App command → hardware
    api.onCommand((id, key, value) => {
      if (key === "on") client.setState(value);
    });

    // Poll device every 5s for state changes
    const interval = setInterval(async () => {
      const state = await client.getState();
      api.updateDeviceState(deviceId, { on: state.power });
    }, 5000);

    api._interval = interval;
  },

  stop() {
    clearInterval(api._interval);
  },
};
```

#### Event-driven (MQTT, WebSocket, push)

```javascript
module.exports = {
  start(config, api) {
    const mqtt = require("mqtt").connect(config.broker);
    const deviceId = `device-${config.deviceId}`;

    api.registerDevice({
      id: deviceId,
      name: config.name,
      type: "light",
      capabilities: ["on", "brightness"],
      state: { on: false, brightness: 100 },
    });

    // Incoming events: device → hub
    mqtt.subscribe(`device/${config.deviceId}/state`);
    mqtt.on("message", (topic, payload) => {
      const data = JSON.parse(payload);
      api.updateDeviceState(deviceId, {
        on: data.on,
        brightness: data.brightness,
      });
    });

    // Outgoing commands: app → device
    api.onCommand((id, key, value) => {
      mqtt.publish(`device/${id}/set`, JSON.stringify({ [key]: value }));
    });
  },

  stop() {
    // mqtt.end()
  },
};
```

#### Multi-device (discovery protocol)

```javascript
module.exports = {
  start(config, api) {
    const devices = new Map();

    // Discover devices on LAN
    discover().forEach(registerOne);

    function registerOne(device) {
      const id = `device-${device.mac.replace(/:/g, "")}`;

      api.registerDevice({
        id,
        name: device.name,
        type: mapType(device.model),
        capabilities: device.capabilities,
        state: device.initialState,
      });

      devices.set(id, device);
    }

    api.onCommand((deviceId, key, value) => {
      const device = devices.get(deviceId);
      if (device) device.set(key, value);
    });
  },

  stop() { /* cleanup */ },
};
```

### 1.8 config.schema.json

The schema defines the UI form shown in the mobile app and is enforced by the hub on
save. Section 3 is the canonical reference for its shape, supported keys and validation
rules — including the enforced/app-only split; do not copy field properties from other
platforms. The backend reads `<installDir>/<package>/config.schema.json` at runtime,
serves the raw file at `GET /api/v1/plugins/:id/config-schema`, and the app renders it
dynamically. Lint a schema with `make schema-lint` from the repo root (all sibling
plugin repos) or `cd backend && go run ./cmd/schema-lint path/to/config.schema.json`
(one file). CI lints the checked-in contract fixtures.

Without a schema the app falls back to flat key/value inputs behind "Advanced".

### 1.9 Error Handling

The runtime catches uncaught exceptions and unhandled rejections and sends them to the Go backend as error-type messages. Your plugin doesn't need to wrap everything in try/catch, but doing so gives you better error messages:

```javascript
api.onCommand((deviceId, key, value) => {
  try {
    client.set(key, value);
  } catch (err) {
    api.log.error(`Failed to set ${key}: ${err.message}`);
  }
});
```

### 1.10 Publishing & Installation

The hub installs a plugin by **cloning its git repository** into
`<installDir>/<package>` and running `npm install`. The registry
([`doimus-plugins`](https://github.com/doimushome/doimus-plugins)) is just the catalog
that supplies the repository URL.

**Install**:

```
POST /api/v1/plugins/install
{ "package": "doimus-foo", "repository": "https://github.com/you/doimus-foo", "config": {...} }
```

- `package` is the directory to clone into; it must be a plain name, never an npm scope
  (`@doimus/foo` is rejected).
- `repository` is required — the git URL to clone.
- `config` is optional.
- `native` / `source` are **not** read; there is only one runtime.

Publishing to npm is optional and is not part of this install path.

### 1.11 Device UI Descriptor (`metadata.ui`)

Plugins can tell the mobile app **how to render the device-detail screen** by attaching a declarative descriptor under `metadata.ui` at `registerDevice` time. The app renders it generically — no per-plugin UI code. This is how rich devices (water heaters, thermostats, purifiers) surface controls that don't fit the built-in device-type UIs.

**How it works**

```javascript
api.registerDevice({
  id: deviceId,
  name: "Ariston Heater",
  type: "thermostat",
  capabilities: ["power", "target_temp", "mode", "boost", "imemory", "scheduled", "green"],
  state: { power: false, target_temp: 52, mode: 1, boost: false, /* ... */ },
  metadata: {
    ui: {
      sections: [
        {
          title: "Water heater",
          rows: [
            { "type": "toggle", "key": "power", "label": "On/Off" },
            { "type": "value", "key": "available_showers", "label": "Available showers", "format": "count/max", "secondary_key": "max_showers" },
            { "type": "stepper", "key": "target_temp", "label": "Target temperature", "min_key": "min_target_temp", "max_key": "max_target_temp", "step": 0.5, "unit": "celsius" },
            { "type": "value", "key": "temperature", "label": "Current temperature", "unit": "celsius" },
            { "type": "toggle", "key": "boost", "label": "Boost" },
            { "type": "toggle", "key": "imemory", "label": "iMemory" },
            { "type": "toggle", "key": "scheduled", "label": "Scheduled" },
            { "type": "toggle", "key": "green", "label": "Green" }
          ]
        }
      ]
    }
  }
});
```

**Contract**

- When `metadata.ui` is present, the app renders the descriptor rows **instead of** the built-in device-type hero. When absent or invalid, the app falls back to its default rendering — the descriptor is purely additive.
- The descriptor is **authoritative**: if a plugin re-registers the same device id without a `ui` key, the stored descriptor is deleted. Other metadata keys are merged on re-registration, except the plugin-owned keys (`ui`, `notification_cooldown`, `activity`, `icon`, `virtual`, `subtitle`, `network`), which are dropped when the plugin stops sending them. `hidden` is owned by the hub and the user and is never cleared by a plugin re-registration.
- Every **writable** row `key` must be declared in `capabilities` (the hub validates `POST /api/v1/devices/:id/set` against them) and handled in your `api.onCommand`. Read-only `value` rows do not need a capability.
- Descriptor-managed state keys are hidden from the generic read-only key/value list, so they don't appear twice.
- The descriptor is evaluated from `metadata.ui`; re-register the device (same ID) to push an updated descriptor at runtime (e.g. after variant/discovery reveals extra features). The hub upserts and broadcasts `device_updated` with the new metadata.
- The environment temperature/humidity chart is suppressed for descriptor-driven devices — the descriptor owns how temperatures are shown.
- **An unparseable row is dropped silently**: an unknown `type`, a `slider` missing `min`/`max`, or a `segment` with no valid options removes that row, and if every row is invalid the app falls back to the built-in hero. A row's `icon` is parsed but not rendered.

**Row types**

| Type | Behavior | Fields |
|---|---|---|
| `toggle` | On/off switch; sends `{ key: !current }` | `key`, `label`, `icon?` |
| `value` | Read-only readout | `key`, `label`, `unit?`, `format?`, `secondary_key?` |
| `table` | Read-only aligned rows (Intelligence detail sheet) | `key`, `label` |
| `stepper` | Numeric `−`/`+` buttons; sends `{ key: newValue }` | `key`, `label`, `min?`, `max?`, `min_key?`, `max_key?`, `step` (default 1), `unit?` |
| `slider` | Numeric slider; sends `{ key: value }` on release | `key`, `label`, `min` (required), `max` (required), `step?`, `unit?` |
| `segment` | Enumerated picker; sends `{ key: selected.value }` | `key`, `label`, `options: [{ value, label }]` |
| `button` | Momentary action; sends `{ key: value ?? true }` to `onCommand`, or runs the plugin action named `key` when `invoke: "action"` | `key`, `label`, `icon?`, `value?` (any JSON), `primary?`, `invoke?` |

`button` is for commands with no persistent state (charge dock, live-view start/stop,
intercom unlock). When `invoke` is `"action"`, tapping calls the plugin's `onAction`
handler with the action named `key` and `{ deviceId }` in params — no state key is
written and nothing lands in the device timeline (use this for transient buttons
like "Start learning" / "Accept"). Such a row needs no capability. Otherwise the
`key` must be declared in `capabilities` and handled in `onCommand`; the plugin
typically does not persist it in device state. The optional `value` sends arbitrary
JSON instead of `true`. `primary: true` renders the filled accent button (use it for
the screen's main action — when any descriptor button is present, the intelligence
sheet demotes the standalone Configure button to secondary).

**`primary_toggle_gate`** (Intelligence detail sheet): disables the primary `on`
switch until a plugin state key matches, with a hint line underneath:

```json
"ui": {
  "primary_toggle_gate": { "state_key": "can_replay", "equals": true, "hint": "Start learning and accept a script to enable replay" },
  "sections": [ /* ... */ ]
}
```

Recompute the `hint` when the blocking reason changes (re-register the device), so it
names the actual next step instead of a generic message.

A `table` row reads `state[key]` as an array of objects with `room`, `now`, `set`,
`state`, `valve`, `reading`, `offset` and `detail` strings. The app renders four
aligned columns (room / now / set / state) and reveals the rest when a row is
tapped. `Off` in `set`/`state` renders as a state, not a temperature.

**`value` `format` values**

| Format | Display |
|---|---|
| `raw` (default) | State value as-is, plus `unit` if provided |
| `celsius` | `24.5°C` / `°F` (honours the app temperature scale) |
| `percent` | `42%` |
| `count/max` | `2/4` — value over `state[secondary_key]` |
| `long_text` | Collapsed row that expands into a left-aligned paragraph (Intelligence detail sheet) — for per-item breakdowns instead of a long inline readout |

**`stepper` bounds**: prefer `min`/`max` literals. Use `min_key`/`max_key` to read bounds from state keys the plugin updates at runtime (e.g. `min_target_temp`, `max_target_temp`).

**Example lifecycle** (Ariston): register with a base descriptor, discover the API variant, then re-register with the variant-aware descriptor (only the modes the device supports, showers row only when the device reports `avShw`/`maxAvShw`).

### 1.12 Activity Timeline (`metadata.activity`)

The device-detail screen shows a **Activity** section (last 24h of state-change events) for every device. The hub only records events for a small built-in set of keys (`on`, `motion`, `contact`, `locked`, `battery_low`, `temperature`, `humidity`, `target_temp`, `position`, `power`). Continuous sensor values your plugin exposes — air quality, occupancy, RSSI, battery level, flow, etc. — will show **"Nothing to report"** unless you opt them in.

Declare which state keys are activity-worthy at `registerDevice` time via `metadata.activity`:

```javascript
api.registerDevice({
  id: deviceId,
  name: "Office AQI",
  type: "sensor",
  capabilities: ["aqi_present", "pm25", "pm10", "co2"],
  state: { aqi_present: false, pm25: 12, pm10: 8, co2: 480 },
  metadata: {
    activity: {
      pm25: { label: "PM2.5",   threshold: 5 },   // log when |Δ| ≥ 5 µg/m³
      pm10: { label: "PM10",    threshold: 5 },
      co2:  { label: "CO₂",     threshold: 50 },  // ppm
      // bool keys need no entry — they are tracked automatically;
      // declare them only if you want a friendly label in the message.
      aqi_present: { label: "Air quality reading" },
    },
  },
});
```

**Contract**

- **Form**: `{ "<key>": { "label": string?, "threshold": number? } }`. The array form `{ "activity": ["pm25", "occupancy"] }` is accepted by the hub (label = "", threshold 0) but the mobile app only renders friendly labels for the **object** form — use the object form.
- **Numeric keys**: an event is recorded when the absolute delta reaches `threshold` (default `0` = any change). The initial-sync window (10s after registration) still suppresses startup noise.
- **Bool keys**: already produce events automatically; `metadata.activity` only adds a nicer label to the activity message.
- **Labels**: when a label is provided, the mobile app shows it in the activity row instead of the raw key name.
- **Event type**: opted-in keys that aren't in the built-in set are recorded as `value_changed` with the old → new values.
- The declaration is read from device metadata on every state update; re-register the device (same ID) to push an updated declaration at runtime.

**Special case: `heating_state` on a heat-only thermostat**

For a device of type `thermostat` that declares the `heating_state` capability and has no `on` or `power` key in either state or `capabilities`, a **foreign plugin command** (a `device_command` from another plugin — internally, `UpdateStateWithSource` with a non-empty `sourcePluginID`) changing `heating_state` from `0` (off) to `1` (heating) or from `1` to `0` is recorded as a synthetic `on` / `bool_changed` entry ("Turned on" / "Turned off"). Ordinary state writes and a plugin's writes to its own devices (`sourcePluginID` empty) never produce it, and `min_target_temp` is not enough to qualify a device.

Only the exact `0`↔`1` transitions map. `2` (cooling), unknown codes, negatives, fractional values and non-numeric junk all fall through to normal handling (for a foreign plugin write, an ordinary `heating_state` `value_changed` entry). Values are coerced first: numeric forms (JSON numbers, integers, numeric strings like `"0"`/`"1"`) and booleans (`false`→`0`, `true`→`1`, including `"false"`/`"true"`) are accepted consistently; unparseable strings and any code other than 0/1/2 are invalid. If the same write also contains `on` or `power`, the real keys win and no synthetic entry is created. The entry is attributed with `source_plugin_id` and appears in `GetPluginTimeline(pluginID)` like other foreign-plugin actions; this one scoped branch bypasses the 10s initial-sync suppression so a command issued then is not silently dropped. This is a **per-device display convention, not a hub-wide meaning of `heating_state = 0`**: `heating_state` remains tri-state everywhere else (`0` = not heating), notably for reversible `air_conditioner` devices and for devices that expose a real `on` or `power` key.

**What NOT to declare**: keys the hub already tracks (they'd double as no-ops, but declaring them is pointless), and high-frequency noise like raw `voltage` or `rssi` without a sensible threshold.

---

## 2. Runtime Internals

For agents working on the plugin runtime or sandbox code.

### 2.1 Architecture

```
Go Plugin Manager
  └─ Node.js child process (per plugin)
       └─ runner-native.js (embedded in Go binary via go:embed)
            └─ Plugin code (require'd from node_modules)
```

Communication: **newline-delimited JSON** over stdin/stdout.

### 2.2 Protocol

**Go → Node** (stdin), each carrying the target `plugin_id`:

```json
{ "type": "start",            "plugin_id": "...", "package": "doimus-foo", "config": "<json-string>", "permissions": ["camera"] }
{ "type": "command",          "plugin_id": "...", "command_id": "n", "device_id": "uuid", "key": "on", "value": true }
{ "type": "webrtc_command",   "plugin_id": "...", "device_id": "uuid", "webrtc_signaling": { "action": "start" } }
{ "type": "action",           "plugin_id": "...", "action": "vendor.link.start", "action_id": "n", "params": {} }
{ "type": "device_event",     "plugin_id": "...", "device_id": "uuid", "source_plugin_id": "...", "device_name": "Living room lamp", "device_type": "light", "device_capabilities": ["on", "brightness"], "state": { "on": true } }
{ "type": "device_snapshot",  "plugin_id": "...", "devices": [ { id, name, type, room, plugin_id, state, capabilities }, ... ] }   // once per accepted subscribe_events
{ "type": "set_config",       "plugin_id": "...", "config": "<json-string>" }
{ "type": "set_oauth_tokens", "plugin_id": "...", "tokens": { "access_token": "...", "refresh_token": "...", "token_type": "Bearer", "expires_at": 0 } }
{ "type": "stop",             "plugin_id": "..." }   // unload one plugin
{ "type": "stop" }                                   // unload the whole host
```

**Node → Go** (stdout), also routed by `plugin_id`:

```json
{ "type": "device_register",  "plugin_id": "...", "device": { id, name, type, state, capabilities, metadata } }
{ "type": "device_update",    "plugin_id": "...", "device_id": "uuid", "state": { "on": true } }
{ "type": "log",              "plugin_id": "...", "level": "info", "message": "..." }
{ "type": "error",            "plugin_id": "...", "message": "..." }
{ "type": "plugin_warning",   "plugin_id": "...", "code": "...", "message": "..." }
{ "type": "mjpeg_frame",      "plugin_id": "...", "device_id": "uuid", "camera_id": "main", "jpeg_path": "/tmp/.../frame.bin" }
{ "type": "image",            "plugin_id": "...", "device_id": "uuid", "image_key": "snapshot_latest", "image_path": "/tmp/.../image.bin", "image_mime": "image/jpeg" }
{ "type": "webrtc_signaling", "plugin_id": "...", "device_id": "uuid", "webrtc_signaling": { } }
{ "type": "subscribe_events", "plugin_id": "..." }                     // requires devices:read
{ "type": "device_command",   "plugin_id": "...", "device_id": "uuid", "key": "color_temp", "value": 3000 }   // requires devices:write
{ "type": "started",          "plugin_id": "...", "ok": true }   // reply to start: start() ran (or load failed)
{ "type": "command_result",   "plugin_id": "...", "command_id": "n", "device_id": "uuid", "key": "on", "ok": true, "error": "..." }
{ "type": "action_result",    "plugin_id": "...", "action_id": "n", "ok": true, "result": { } }
{ "type": "mem",              "plugin_id": "",    "rss": 0, "heap_used": 0, "heap_total": 0 }
```

Lines are newline-delimited JSON, capped at **4 MiB** — an oversized line is dropped
and the loop continues. The outbound buffer holds 256 messages; a full buffer drops
sends. `webrtc_command` is buffered until the plugin registers its command handler.

Every `command` carries a `command_id` and is answered with exactly one
`command_result` (ok, or `error` when the handler rejects or none is registered);
the hub logs/counts rejections and timeouts (30 s) asynchronously instead of
dropping them silently. `start` is answered with `started`;
the hub waits up to 20s before marking the plugin running. The 30s `mem` sample
is also the liveness heartbeat: a plugin that stops reporting for 2 minutes is
treated as unresponsive and restarted.

### 2.3 Sandbox Configuration

```go
SandboxConfig{
  PluginID:    string,
  PackageName: string,    // resolved from the plugin directory
  Config:      string,    // JSON string of user config
  Permissions: []string,  // declared plugin permissions (empty = unrestricted legacy)
  NodePath:    string,    // path to node binary
  InstallDir:  string,    // directory containing the plugin
}
```

Node process args: `node --max-old-space-size=<heap> --preserve-symlinks <runner>.js <installDir> <transferDir>`
— the package name arrives in the `start` message, not on argv.

Heap cap: `plugins.node_heap_mb`, default **100**. It bounds V8's old space only —
not native/code memory, which is often the larger part of RSS.

Isolation: each plugin runs in its own Node process under the dedicated
`doimus-plugins` uid (when that user exists — the container image creates it).
The hub keeps only `CAP_SETUID`/`CAP_SETGID`, so plugins cannot read the hub's
0600 files: `config.yaml` (with `server.secret` and `jwt_secret`), `doimus.db`,
`pairing-pin.txt`. Each plugin gets a scrubbed environment (`PATH`, `HOME`,
`DOIMUS_DATA` pointing at `<data>/plugin-data/<package>`, which is also its
working directory); it does not inherit the hub's environment. The hub data dir
is `0711` (traversable, not listable).

If the `doimus-plugins` user is missing or the hub lacks permission to switch
credentials, the hub falls back to Linux **PID and mount** namespaces, and if
that is unavailable too it runs the plugin with the hub's permissions — the
reduced isolation is surfaced as a `sandbox_isolation_unavailable` warning
rather than failing silently. There is **no network namespace** (egress is
unrestricted) and **no rlimits are applied** — the `RLIMIT_AS`/`NOFILE`/`NPROC` claim
in earlier revisions does not match the code. Permission gates (`camera`,
`devices:*`) are enforced on the Go side of the sandbox boundary; the runner's
own checks are friendly reporting only, because plugin code shares the Node
process with the runner.

### 2.4 Plugin Lifecycle

1. **Install**: `npm install` → persist to SQLite → `startPlugin()`
2. **Start**: Write runner-native.js to temp dir → spawn Node → send `{"type":"start","config":"...","permissions":[...]}` → wait for `started` (20s timeout; load failure or a blocking `start()` marks the plugin error)
3. **Running**: Plugin calls `api.registerDevice()` → Go saves to registry → broadcasts `device_added`. The 30s `mem` sample doubles as a heartbeat; 2 minutes without one marks the plugin unresponsive and restarts it.
4. **Config update**: Config saved to SQLite → sandbox stopped → restarted with new config
5. **Crash**: `OnCrash` callback triggers auto-restart with exponential backoff (10s → 20s → 40s → 80s → 120s cap)
6. **Stop/Remove**: Send `{"type":"stop"}` → kill process → cleanup temp files → `npm uninstall`

### 2.5 State Buffering

If a plugin sends `device_update` messages before `device_register`, the Go backend buffers them. When the device finally registers, all buffered updates are flushed and merged into the initial state. This handles race conditions where plugins push state before calling `registerDevice`.

### 2.6 Auto-Restart on Crash

When a plugin sandbox process exits unexpectedly:
1. Status set to `"error"`
2. Process restarted with latest config after exponential backoff
   (10s → 20s → 40s → 80s → 120s cap; the counter resets after 10 minutes of stable uptime)
3. Restart count incremented, persisted, and broadcast via WebSocket
4. If plugin was removed or disabled during the wait, restart is cancelled
5. After 10 consecutive failures automatic restarts pause and the plugin is left in
   `error` with a `plugin_restart_limit` warning until restarted manually (or re-enabled)

### 2.7 Device Metadata Filtering

The backend strips noise keys from device metadata:
- `service_inventory`, `identity_reason`, `identity_serial`, `identity_stable`

And from device state:
- `manufacturer`, `model`, `name`, `serialnumber`, `serial_number`, `serial`, `firmware`, `firmwarerevision`, `statusactive`

### 2.8 Device ID Collision Handling

- **Same plugin, same ID**: Device is upserted (name, room, user-managed fields preserved)
- **Different plugin, same ID**: Refused while the owning plugin is running, or when the
  id is hub-owned (`weather-core`, `people-at-home`) — a registration must not re-point
  another owner's actuation routing. If the owner plugin is not running, the incoming
  plugin adopts the device: the collision is bridged with user-managed fields preserved
  (the retire-and-replace flow), and the overwrite happens via SQLite ON CONFLICT upsert.
- **Same plugin, different ID, same name**: Warning logged (naming collision)

---

## 3. Config Schema Format

`config.schema.json` drives the app's config form **and is enforced on save**. The
config schema uses a `schema` wrapper with `type: "object"` and `properties`:

```json
{
  "schema": {
    "type": "object",
    "properties": {
      "field_name": { "type": "string", "title": "Display Name", "required": true }
    }
  }
}
```

**Legacy flat format** (still accepted, but new plugins should use `properties`):

```json
{
  "schema": {
    "field_name": { "type": "string", "title": "Display Name" }
  }
}
```

Both are supported: the hub's `registry.ParseConfigSchema()` and the mobile app's
`extractSchemaFields()` check for `properties` first and otherwise treat the schema
object as a flat property map. The two must derive the **same flattened paths** or
validation would reject values the app produced:

| Shape | Path |
|---|---|
| nested object | `options.local.subnet` |
| array of objects | `cameras[].password` in the schema, `cameras[0].password` in a submitted config |
| scalar array | `devices` (elements are `devices[0]`, `devices[1]`, …) |

Keywords fall into three groups: **hub-enforced** (`type`, `required`, `minimum`/
`maximum`, `maxLength`, `pattern`, `oneOf`/`enum`, nested `properties`, `items`, `advanced`,
`showWhen`, `format: "password"`); **app-only presentation** (`title`, `description`,
`placeholder`, `default`, `helpUrl`, `discover`, `add`, `groups`/`group`, and the
`oauth_url` and `web_auth_capture` field types); and **ignored** (`anyOf`, legacy
`condition.functionBody`, `minLength`, and every `format` except `password`). `type: "secret"` is masked by the app and redacted by the hub like
`format: "password"`. `make schema-lint` rejects unsupported keywords and types.

### 3.1 Field Types in the Mobile UI

| Schema type | UI component |
|---|---|
| `string`, `integer`, `number` | `OutlinedTextField` |
| `boolean` | `Switch` |
| `array` | Indexed inputs + "Add" button |
| `object` | Nested fields; without `properties`, a JSON text field |
| `secret` | Masked text field (the hub also redacts the value) |
| `string` with `oneOf`/`enum` | `ExposedDropdownMenuBox` (dropdown) |
| `oauth_url` | Authenticate button (hub-brokered OAuth) |
| `web_auth_capture` | Browser sign-in button that fills the target config values |
| `web_login` | Credential sign-in form the hub hosts (see §3.2) |
| No schema present | Flat key-value text inputs, behind "Advanced" |

### 3.2 Keys that keep the setup form small and safe

| Key | Effect |
|---|---|
| `"format": "password"` | The app masks the field with a reveal toggle, and the hub **redacts** the value in every client response (REST and WebSocket), substituting `registry.SecretSentinel` (`__DOIMUS_KEEP__`). The client posts the sentinel back unchanged when the user did not edit the field, and the hub restores the stored value (`registry.RestoreConfigSecrets`). Redaction happens in `Plugin.MarshalJSON`, so no handler can forget it. A plugin always sees the real value in `getConfig()`. |
| `"advanced": true` | The app collapses the field under an "Advanced" disclosure (collapsed by default). |
| `"showWhen": {"field": "...", "equals"\|"notEquals"\|"in"\|"notIn": ...}` | Declarative visibility, evaluated by **both** the app and the hub. The legacy `condition.functionBody` is evaluated by neither and is rejected by the linter, so `required` is never enforced on those fields. |
| `"discover": {"action": "...", "params": {...}, "valueKey": "ip", "labelKey": "name", "hint": "..."}` | The app renders a "Scan" button that calls `POST /api/v1/plugins/:id/action` and offers the returned `{"candidates":[{"name","ip"}]}` as a pick list which fills the field. Manual entry remains available. |
| `"helpUrl": "https://..."` | Renders a "Where do I find this?" link. Prefer it to a paragraph of `description`. |

A `web_login` field declares `action`, `statusAction`, optional `codeAction`, at least one
`fields` entry (`name`, `label`, `type`, `placeholder`, `autocomplete`) and optional `title`,
`description`, `buttonLabel`, `doneLabel` and `submitLabel`. The hub renders a credential
form on its setup page: a start result of `{"ok":false,"needsCode":true,"message":"…"}`
reveals the two-step code form (posting `{"code":"…"}` to `codeAction`), and the page polls
`statusAction` until `{"state":"linked","deviceCount":N}`. A flow that continues on a vendor
browser page (OAuth device authorization) can return the address in `qr` — when it is an
`https://` URL the page shows it as a tappable link while it waits; non-URL `qr` payloads
keep the app-link QR flow.

The `doimus` block of `package.json` additionally supports
`"test_action": "<action>"`, which names the action behind
`POST /api/v1/plugins/:id/config/test` — the check the app runs after every config
save, reporting the result before it closes the sheet. The
action should resolve `{"ok": true, "message": "…"}` or
`{"ok": false, "message": "<the vendor's reason>"}`; a plugin-reported failure is
returned as HTTP 200 with `ok: false`, because the message is meant for the user.
When the config is pushed live (`set_config`) to a running plugin subscribed to
device events, the hub replays the device graph (`device_snapshot`) right behind
it on the plugin's stream — so a plugin that restarts its runtime in
`setConfig()` still has the device list back before the test action arrives.

### 3.3 Validation and failure behaviour

- On save (`PATCH /api/v1/plugins/:id/config`) the hub validates the submitted config
  against the schema: `type`, `enum`, `pattern`, `minimum`/`maximum` always, plus
  `required` — for fields that are visible per `showWhen`/declarative rules. `required`
  is **not** enforced for fields inside arrays: an array row may be written by the
  plugin rather than typed by the user (Tapo persists discovered cameras, Tuya writes
  partial override rows), so item-level `required` would reject a legitimate save.
  Array values are still type-checked. A field carrying the legacy
  `condition.functionBody` is never `required`-enforced either.
- A violation returns **HTTP 422**:
  `{"data": null, "error": "config validation failed", "details": [{"path", "code", "message"}]}`
  with `code` one of `required` / `type` / `enum` / `pattern` / `min` / `max`.
- **Undeclared keys are warnings, not errors** — the hub logs them and stores the config
  anyway, so a hand-edited or older config can always be re-saved.
- **Install is not blocked on config**: `POST /api/v1/plugins/install` checks only the
  keys actually supplied, because the app installs with an empty config and configures
  afterwards. Install-time problems are logged.
