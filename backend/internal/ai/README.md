# Doimus AI Engine — Needle 3

Offline natural-language control for smart-home devices, replacing the
earlier assistant plugin.

## Architecture

```
User text → Needle (tool-calling) → confidence gate → guard validation → device command
```

The engine declares a fixed set of 4–5 generic tools (`set_power`,
`set_brightness`, `set_position`, `set_temperature`, plus `set_extra` when
devices expose other tunable settings). Devices ride as a compact one-line-per-device
context list, not as tools, so the static prefix stays far below the model
context budget at any fleet size.

The engine has three layers:

1. **Engine** (`engine.go`) — manages conversation history, calls Needle, handles confidence gating
2. **Guards** (`guards.go`) — security policy ported from the earlier assistant plugin (14 test cases)
3. **Client** (`client_*.go`) — a mock for plain Go tests and the Cactus native inference engine in hub builds

## API endpoints

| Method | Path | Description |
|--------|------|-------------|
| POST | `/api/v1/ai/command` | Submit natural language command |
| GET | `/api/v1/ai/status` | Check if Needle is loaded |

Both are JWT-authenticated (under the `/api/v1` group).

## Configuration

In `config.yaml`:

```yaml
ai:
  enabled: true
  allow_sensitive_control: false  # permits locks, water heaters, alarm panels, valves, vacuums
  allow_all_devices: false        # permits any device type beyond defaults
```

The engine is enabled by default. Set `enabled: false` to disable it. Existing
`ai.layers: 0` configs migrate to disabled; valid legacy values from 1 to 20
enable the default full Needle 3 model.

## Runtime and model

The Docker dev and production builds statically link the Cactus 4.1.4 archive
and include its LLVM 21 libc++ runtime for Linux ARM64 or x86-64. The archive is
downloaded from a pinned Hugging Face revision and SHA-256 verified during
image build.

On first run, the hub downloads the 35 MB Needle 3 model from a pinned
Hugging Face revision, verifies its size and SHA-256, and saves it to
`$DOIMUS_DATA/models/needle3.cact`. Model download and loading happen in the
background; the hub remains available and `/api/v1/ai/status` reports
`ready: false` until inference is ready. That first download requires internet
access; subsequent inference is local.

`POST /api/v1/ai/command` applies validated commands from Cactus's
`function_calls` to the device registry and forwards them to the owning plugin.
Suppressed calls return no action. Calls below the 0.15 confidence floor are
returned as pending and are not applied — the local Needle model scores clear
commands around 0.2–0.6, so a generic 0.7 gate made nearly every set command a
no-op. State questions never write, ambiguous device names are refused, and
only declared tools with valid values reach the registry.

### Security guardrails

All guards from the original plugin apply verbatim:

| Guard | Behavior |
|-------|----------|
| Read-only protection | Won't let model write sensor values (temperature, battery, motion, etc.) |
| Sensitivity gating | Locks, thermostats, water heaters, air conditioners, alarms, sirens, valves, garage doors and vacuums require `allow_sensitive_control: true` |
| Default scope | Lights, switches, blinds, fans, plugs, appliances, purifiers, humidifiers and read-only sensors without opt-in |
| Capability validation | Refuses capabilities not declared by the device |
| Self-command block | Assistant cannot command itself |
| Primitive enforcement | Rejects objects/arrays as capability values |
| Unknown device rejection | Guards against model-invented device IDs |

## Testing

### Unit tests (pure Go mock)
```bash
go test ./internal/ai/... -v
```
The default test build uses the deterministic mock and needs no model or Cactus
runtime.

### Integration test (real Needle)
```bash
go test ./internal/ai/... -tags "needle_cgo,needle_cgo_integration" -v
```
End-to-end classification against the real model. It downloads the model if
needed and requires the Cactus files from the hub Docker build at
`/opt/cactus/lib`.

## Files

| File | Purpose |
|------|---------|
| `types.go` | Shared types, guard constants, utility functions |
| `engine.go` | Engine with history, classification, confidence gating, execute pipeline |
| `guards.go` | Security policy (port of the earlier assistant plugin's validateCommand) |
| `tools.go` | Device → Needle tool defs, response/confirmation formatting |
| `client_interface.go` | ClientInterface definition and Cactus response shape |
| `client_mock.go` | Deterministic test client (default Go build) |
| `client_real.go` | Cactus C API wrapper (gated behind `needle_cgo` build tag) |
| `model_download.go` | HF download with size verification |
| `integration_test.go` | End-to-end test with real Needle (gated) |
| `lib/.gitkeep` | Placeholder for local Cactus runtime files |
