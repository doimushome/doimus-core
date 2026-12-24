# Intelligence

An intelligence service is a plugin that owns no hardware. It watches the devices other
plugins expose, computes something useful, commands those devices back, and
publishes its own state as a virtual accessory. The plugin contract calls the
same thing an **orchestrator**; both words describe one pattern, not a second
runtime. `doimus-adaptive-lighting` is the reference implementation.

The hub itself uses the same idea for facts that do not depend on installed
plugins: weather (`weather-core`) and the count of people at home
(`people-at-home`). Those are hub-owned virtual devices; intelligence plugins are
plugin-owned.

## What the user sees

To a user, an intelligence service is a line in the **Intelligence** tab of
the app — not a device tile, because it is a process, not an accessory. Its card carries
a plain-language sentence supplied by the plugin (`metadata.subtitle`), an
on/off switch for the whole feature, and an Activity list of the changes it
forced on real accessories. Automations can trigger on its state like any
other device.

Copy-ready pitch:

> An intelligence service is a small local service that looks after a whole group of
> devices for you. It reads what your accessories report, decides what should
> change, and adjusts them — gently, and only when you have not stepped in
> yourself. You can pause it with one switch, see what it did in Activity, and
> use its state in automations. It runs on your hub: no account, no cloud.

## Where logic belongs

| Need | Home |
|---|---|
| Introduce a new physical device or a new transport | A normal device plugin |
| A device's own controls and state | That device's driver |
| Continuously optimise or coordinate devices using other signals (weather, time, presence, usage) | An intelligence service — a native plugin with the three `devices:*` permissions |
| A simple "when X, do Y" rule | The existing automation engine |
| A hub-wide fact independent of installed plugins (weather, occupancy aggregate) | A hub service in `doimus-core`, publishing a hidden virtual device |

No new process type, plugin category or abstraction is needed for an intelligence service.
Before inventing one, check whether an automation rule already does the job.

Keep the split between driver and policy: a device plugin only exposes and commands its
own hardware and does not grow an optimisation mode of its own — even when the policy
steers a single device (e.g. `doimus-adaptive-water-heater` optimises a water heater's
target and modes while the heater's plugin stays a driver). Do not use an intelligence
service when a single trigger/action rule is enough, or when two intelligence services
would command the same key without arbitration. An intelligence service must not claim
another plugin's or the hub's device id, and must not poll devices it can mirror.

## Building one

Declare exactly the capabilities you use in `package.json`:

```json
{
  "name": "doimus-my-intelligence",
  "doimus": {
    "type": "native",
    "permissions": ["devices:read", "devices:write", "devices:virtual"]
  }
}
```

Omitting the block is the legacy *unrestricted* path, not a shortcut; an empty
array grants nothing. Each key gates one API:

| Permission | Gates |
|---|---|
| `devices:read` | `api.subscribeDeviceEvents()` — the one-time snapshot plus the live event fan-out |
| `devices:write` | `api.setDeviceValue(id, key, value)` — commands to foreign devices |
| `devices:virtual` | `api.registerDevice({ …, metadata: { virtual: true } })` |

The five moves:

1. **Mirror.** Call `subscribeDeviceEvents()` in `start()`. Fill a local map
   from `onDeviceSnapshot(devices)`, then keep it current in `onDeviceEvent()`.
   Compute from the mirror, never from a live device call.
2. **Compute.** Run the algorithm on an interval (60 s is smooth and cheap)
   or directly in the event handler, from that mirror.
3. **Command with bookkeeping.** Record every value you issue in a
   `lastIssued` map. When an event reports a different value, a human changed
   it — pause that device for a while instead of fighting them. Values equal
   to your record are echoes of your own command.
4. **Only command declared keys.** Skip keys a device does not list in
   `capabilities`; the hub drops them, and a colour-temperature write to a
   dimmable-only bulb is wasted work.
5. **Publish one status device.** Register a virtual sensor carrying your
   computed state, a `metadata.subtitle` sentence, and an `on` capability.
   Commands to that virtual device come back through your own `onCommand`.

Skeleton — the real contract, including all 15 API members, is in
[`PLUGIN.md` §1.3.1 and the Plugin API table](../PLUGIN.md):

```js
const STATUS_ID = "my-intelligence-status";
const mirror = new Map();
const lastIssued = new Map();
let api, enabled = true, timer, disposers = [];

function compute(device) { /* your algorithm; return null to skip */ }

function evaluate() {
  if (!enabled) return;
  for (const device of mirror.values()) {
    if (!device.capabilities.includes("brightness")) continue;
    const wanted = compute(device);
    if (wanted == null || wanted === device.state.brightness) continue;
    api.setDeviceValue(device.id, "brightness", wanted);
    lastIssued.set(`${device.id}:brightness`, wanted);
  }
  api.updateDeviceState(STATUS_ID, { on: enabled });
}

function start(config, apiRef) {
  api = apiRef;
  disposers = [
    api.onDeviceSnapshot((devices) => {
      for (const d of devices) mirror.set(d.id, d);
      evaluate();
    }),
    api.onDeviceEvent((event) => mirror.set(event.deviceId, event)),
    api.onCommand((id, key, value) => {
      if (id === STATUS_ID && key === "on") enabled = value;
    }),
  ];
  api.subscribeDeviceEvents();
  api.registerDevice({
    id: STATUS_ID,
    name: "My Intelligence",
    type: "sensor",
    capabilities: ["on"],
    state: { on: enabled },
    metadata: { virtual: true, subtitle: "Paused" },
  });
  timer = setInterval(evaluate, 60_000);
}

function stop() {
  clearInterval(timer);
  for (const dispose of disposers) dispose();
}

module.exports = { start, stop };
```

The entry point is CommonJS and also exports `setConfig(config)` in every
shipped plugin — add it when the intelligence service has settings that can change live.

Notes that matter in practice:

- Device ids must be stable across restarts and must not claim another
  plugin's or a hub id (`weather-core`, `people-at-home`). Re-registering the
  same id upserts and preserves the user's name and room assignments.
- Cross-plugin writes are rate-limited per plugin (burst 60, ~2/s sustained) —
  a 1 Hz loop over a handful of devices fits; a runaway loop is throttled.
  `setDeviceValue` is fire-and-forget; confirm through `onDeviceEvent`.
- Commands to keys not present in the target's `capabilities` are rejected as
  `unknown state key` — on the REST path and on `setDeviceValue` alike.
- Type-wide automation actions skip virtual devices, so a rule aimed at "all
  thermostats" never commands an intelligence service's status card; target it
  by id if you really mean to.
- Publish `metadata.kind: "intelligence"` on the status device. The app treats a
  device with that key as an intelligence service (and a virtual one without it
  as a plain accessory); without the key it falls back to the older heuristic of
  "virtual or hub-owned".
- There is no storage API in the plugin runtime. Keep the mirror and
  bookkeeping in memory, or write your own state file under the data directory.
- The hub deletes a plugin's devices — virtual ones included — when the plugin
  is removed.

Test with `node:test` and a mocked hub API. The common fake in
`doimus-skill/plugin-test-and-ship` carries the cross-device members
(`subscribeDeviceEvents`, `onDeviceSnapshot`, `onDeviceEvent`,
`setDeviceValue`, `onAction`) as of this writing; if you copy an older fake
that lacks them, add them before writing tests. Cover the human-override pause,
the declared-capability skip, and the virtual status device.

## References

- [`PLUGIN.md` — Orchestration permissions](../PLUGIN.md) — the host contract
- `doimus-skill/create-plugin/SKILL.md` — "Orchestrators", the five-move pattern
- `doimus-adaptive-lighting` — complete implementation (mirror, sun curve,
  override pause, virtual status card)
- `doimus-core/backend/internal/presence/aggregator.go` and
  `backend/internal/weather/service.go` — hub-owned examples
