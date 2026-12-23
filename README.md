# Doimus

**Local-first smart home platform** — runs on your own hardware: any Linux box, bare metal or in Docker, plus a board image for a Raspberry Pi or Orange Pi.
No cloud account and no telemetry — the hub and the app talk directly over your LAN. The hub and app are free for up to 10 accessories; an optional plan bought in the mobile app unlocks unlimited accessories and covers the project's running costs. The optional push-notification relay (`push.doimus.com`) is off by default. The built-in AI downloads its model once from Hugging Face; prompts and device data stay on the hub.

---

## See it

[![Doimus — a smart home that works when the internet doesn't](./docs/media/doimus-hero.png)](https://youtu.be/ouP4fs8PHJU)

[Watch the tour on YouTube](https://youtu.be/ouP4fs8PHJU) · [doimus.com](https://doimus.com)

| Every device, one screen | Plugins for your devices |
|:---:|:---:|
| ![Doimus home dashboard](./docs/media/doimus-home.png) | ![Doimus plugins](./docs/media/doimus-plugins.png) |

---

## Architecture

```
┌─────────────────┐     HTTP/WS      ┌──────────────────┐
│   Mobile App    │ ◄──────────────► │   Doimus Hub     │
│  (KMP + CMP)    │    port 8765     │  (Go + SQLite)   │
└─────────────────┘                  │  + Node sandbox  │
                                     │  per plugin      │
                                     └────────┬─────────┘
                                              │
                                     ┌────────▼─────────┐
                                     │   IoT Device      │
                                     │  (Wi-Fi / BLE)    │
                                     └──────────────────┘
```

| Component | Language | Location |
|---|---|---|
| Backend (hub) | Go | [`backend/`](./backend) |
| Provisioning (WiFi AP) | Go | [`backend/cmd/provision`](./backend/cmd/provision) |
| Plugin sandbox | JavaScript (Node.js child process) | [`backend/internal/plugin`](./backend/internal/plugin) + [`shim/runner-native.js`](./backend/internal/plugin/shim/runner-native.js) |
| IoT image builder | Bash + Docker | [`image-builder/`](./image-builder) |
| Mobile app | KMP + Compose Multiplatform | [doimus.com](https://doimus.com) |

---

## Quick Start (Development)

```bash
# Prerequisites: Docker + Compose v2 (make dev runs the stack in Docker),
# plus Go 1.26+, Node.js 22+ and SQLite3 dev headers for building and testing

make dev       # start the hub with hot-reload
make logs      # view logs
make pin       # show the pairing code (production Pi: make pi-pin)
cd backend && go test ./... -timeout 120s
cd backend && go build ./cmd/doimus
```

The hub listens on `http://localhost:8765` by default.

---

## Install with Docker (Linux)

For a Linux host — a spare mini PC, a NAS, or any always-on box with Docker:

```bash
curl -fsSL https://doimus.com/install.sh | sh
```

It installs to `/opt/doimus`, the same layout a flashed board uses, and checks
before it changes anything: Linux on amd64/arm64, Docker Engine with the Compose
plugin, sudo, and that port `8765` is free. If Docker is missing it stops and
prints the install command for your distribution — it never installs Docker for
you. Every failure names the step it happened at.

| Path | What |
|---|---|
| `/opt/doimus/docker-compose.yml` | Production compose, written by the installer (the board's stack) |
| `/opt/doimus/data` | Hub data, owned by uid `1000` (the container's user) |

Re-running the one-liner is the upgrade path: it pulls the newest image and
restarts the container, leaving data and pairings untouched.

Hubs installed this way (and flashed boards) can also update from the app:
**Settings → Hub updates → Install**. The installer sets up a small systemd
watcher on the host. The hub writes an update request when you tap Install, the
watcher pulls that image, recreates the container and rolls back if the new
version never reports healthy — no login on the host needed.

```bash
# logs
docker compose -f /opt/doimus/docker-compose.yml logs -f

# stop (data kept)
docker compose -f /opt/doimus/docker-compose.yml down

# uninstall — stop first, then remove the directory (this deletes the data)
sudo rm -rf /opt/doimus
```

The container uses host networking, so the hub binds `8765` directly on the host
and needs that port free. Enable Docker at boot (`sudo systemctl enable docker`)
or the hub will not come back after a reboot.

If the registry refuses the pull, authenticate once and re-run:

```bash
echo "$GHCR_TOKEN" | docker login ghcr.io -u <your-github-user> --password-stdin
```

### Run the steps yourself

Copy [`docker-compose.prod.yml`](./docker-compose.prod.yml) to
`/opt/doimus/docker-compose.yml`, then:

```bash
sudo mkdir -p /opt/doimus/data
sudo chown 1000:1000 /opt/doimus/data
sudo docker compose -f /opt/doimus/docker-compose.yml up -d
```

The installer writes the same file; it keeps it in step with the copy in this
repo, so the two only differ if one is edited without the other.

### macOS

There is no one-liner for macOS. Docker Desktop runs containers inside a VM, so
`network_mode: host` does not reach the Mac's network and broadcasts/mDNS do not
cross the Docker bridge. The hub runs, but device discovery is limited to the
unicast probes the plugins perform — some devices will not be found.

```bash
mkdir -p ~/doimus/data
# copy docker-compose.prod.yml from this repo to ~/doimus/docker-compose.yml
```

Then edit `~/doimus/docker-compose.yml` so it reads like this (drop
`network_mode: host` and publish the port instead):

```yaml
services:
  doimus:
    image: ghcr.io/doimushome/doimus-core:latest
    restart: unless-stopped
    ports: ["8765:8765"]
    volumes:
      - ~/doimus/data:/home/doimus/.doimus
    # ... keep healthcheck / environment / limits as they are ...
```

Docker Desktop maps ownership for bind mounts, so the container's uid `1000` can
write to `~/doimus/data` without a `chown` — that is why the bind mount is the
simpler route on a Mac. A named volume starts root-owned and would need one.

Then:

```bash
docker compose -f ~/doimus/docker-compose.yml up -d
```

For a hub that must reliably see every device on your LAN, use a Linux host or
flash the IoT image to a board.

---

## Pairing

The pairing code (a 6-digit PIN) is presented by a phone to the hub **once**, on
first connect. On success the hub returns an access token plus a long-lived
refresh token; from then on the app renews itself silently.

**Save the code when you set the hub up** — treat it like a password.

1. Start the hub and read the code: `make dev-detach && make pin` (production Pi: `make pi-pin`).
2. Store the code in your password manager.
3. Open the app, enter the code, pair.

Where it lives on disk:

| Item | Location | Mode |
|---|---|---|
| Plaintext code | `<DOIMUS_DATA>/pairing-pin.txt` | `0600` |
| bcrypt hash | `<DOIMUS_DATA>/config.yaml` → `server.pin_hash` | `0600` |

The code is recoverable via `GET /api/v1/system/pin` (Settings → Security → Hub pairing code).

### If you lose the code

Non-destructive reset (devices, automations, paired phones untouched):

```bash
make pin-reset       # development
make pi-pin-reset    # production OrangePi (SSH)
# or directly: doimus pin  /  doimus pin reset
```

`make reset` is a **factory reset** — wipes DB, plugin config and signing secret. Use only to start over.

---

## Agent access (MCP)

The hub can expose itself to AI agents (Claude Code, Cursor, any Model Context
Protocol client) over MCP. It is **off by default** and served on the hub's own
port behind the hub's own login.

1. In the app open **Settings → Agent access** and turn **MCP endpoint** on.
2. Give the agent a hub token. Easiest is to exchange the hub's pairing code
   (`make pin` / `make pi-pin`, or **Settings → Security → Hub pairing code**):

   ```bash
   curl -X POST http://<hub>:8765/api/v1/system/pair \
     -H 'Content-Type: application/json' \
     -d '{"pin":"123456"}'
   # → {"data":{"token":"eyJ...","refresh_token":"..."}}
   ```

   The app's own token works too (iOS Keychain key `hub_token`, Android
   encrypted prefs key `hub_token`); the hub itself stores no issued tokens.
3. Point the MCP client at the endpoint with a Bearer header:

   ```json
   {
     "mcpServers": {
       "doimus": {
         "type": "http",
         "url": "http://<hub>:8765/api/v1/mcp",
         "headers": { "Authorization": "Bearer eyJ..." }
       }
     }
   }
   ```

Endpoint behaviour and security notes:

- `/api/v1/mcp` answers **404 while disabled** (not discoverable) and **401**
  without a valid token.
- The token is the same 30-day hub JWT the app uses — refresh with
  `POST /api/v1/auth/refresh {"refresh_token":"..."}` (single-use rotation) and
  revoke with `POST /api/v1/auth/revoke {"refresh_token":"..."}`.
- It grants full app-level access: the tools can read every device and write
  any state key the device declares in its `capabilities`. An agent holding it
  can do anything the app can — only enable this for agents you trust, and turn
  it back off when you are done.
- The hub speaks plaintext HTTP on the LAN — use a VPN or a TLS reverse proxy if
  it is reachable from outside your network.

Tools: `list_devices`, `get_device`, `set_device_state`, `list_rooms`,
`set_room_state`, `list_automations`, `trigger_automation`, `list_plugins`,
`get_system_info`.

---

## Configuration

The hub reads `config.yaml` from `$DOIMUS_DATA` (default `~/.doimus`), created on
first run with mode `0600`.

| Key | Default | Notes |
|---|---|---|
| `server.port` | `8765` | HTTP/WS listen port |
| `ai.enabled` | `true` | Local Needle assistant; model downloads on first start |
| `ai.allow_sensitive_control` | `false` | Allow locks, heaters, alarms, sirens, valves, garage doors and vacuums |
| `ai.allow_all_devices` | `false` | Allow device types outside the default safe set |

The hub speaks plaintext HTTP/WS only — terminate TLS at a reverse proxy if exposed beyond the LAN.

Environment overrides:

| Variable | Values | Default |
|---|---|---|
| `DOIMUS_ENV` | `production`, or anything else for development | unset → development |
| `DOIMUS_DATA` | data directory path | `~/.doimus` |
| `DOIMUS_LOG_LEVEL` | any zap level | `debug` (dev) / `info` (prod) |
| `DOIMUS_LOCAL_PLUGINS` | directory of local plugin checkouts | unset; ignored unless non-production |

Endpoint access:

| Endpoint | Auth |
|---|---|
| `GET /api/v1/system/health` | public |
| `POST /api/v1/system/pair` | public, rate-limited 10/min |
| `POST /api/v1/auth/refresh` | public by design, rate-limited 30/min |
| `GET /metrics` | JWT required |
| everything else under `/api/v1/` | JWT required |

All requests are rate-limited per client IP (600/min globally).

`POST /api/v1/system/poweroff` (JWT required) shuts the hub down gracefully and then powers the board off — the safe way to pull an SD card. The container is unprivileged, so it asks the host via a `poweroff-requested` flag in the data directory; a host-side systemd path unit (`doimus-poweroff.path`, installed by the IoT image and by `make deploy`) watches it and runs `poweroff`. On a deployment without the watcher the request fails loudly in the hub log and the board stays up.

`GET /api/v1/system/ssh` (JWT required) reports the board's SSH state: `desired` (what the toggle asked for), `active` (what sshd is actually doing), and `supported` (whether the host watcher ever reported back — false on dev/hand-rolled deployments, where the app hides the toggle). `POST /api/v1/system/ssh {"enabled": true|false}` flips whether sshd is exposed on the board; a host-side systemd watcher (`doimus-ssh-sync.path`, same install path) starts or stops `ssh.service` to match and writes the outcome back. Boards start with SSH off.

`DOIMUS_ALLOW_LOCAL_GIT=1` permits `file://` plugin repo URLs (dev/tests only).

### Backup restores

Database and plugin files are restored via temporary files rather than held in
memory. Restores need enough free disk space for the archive, temporary files,
and safety copy. Older v1 encrypted archives still require memory proportional
to the encrypted archive; newly created encrypted archives use the streaming
format.

### Scheduled backups

Scheduled backups run directly inside the hub core — no plugin and no
plugin-side permission are involved. One schedule per hub supports daily,
weekly or monthly backups at a local `HH:MM` time, in the hub/phone timezone.
Archives can be safe (secrets left out, optionally encrypted with a passphrase)
or migration (secrets included, passphrase required), and are streamed to
**S3-compatible storage** or **WebDAV** with retention pruning of older
`doimus-backup-*.doimus` files.

Configuration, passphrase and destination credentials are stored encrypted in
`hub_config`; API reads redact secrets behind the standard `__DOIMUS_KEEP__`
sentinel. Archives are staged as owner-only temporary files in the hub data
directory (outside `plugin-data`) and removed after upload/failure.

| Endpoint | Purpose |
|---|---|
| `GET /api/v1/system/backup/schedule` | Redacted schedule config + last/next run status |
| `PUT /api/v1/system/backup/schedule` | Save schedule, mode, passphrase and destination |
| `POST /api/v1/system/backup/schedule/run` | Start a manual backup now |
| `POST /api/v1/system/backup/schedule/test` | Test the saved destination |

A missed slot runs once when the hub starts again; uploads retry twice at
15-minute intervals. Google Drive/Dropbox are not part of this pass.

---

## Versioning

Doimus uses **`MAJOR.MINOR.PATCH`** for tagged releases and
**`MAJOR.MINOR.PATCH-dev+<short-sha>`** for untagged builds.

| Source | Example | When |
|---|---|---|
| Git tag (`v0.2.1`) | `0.2.1` | Tagged release |
| Untagged commit | `0.2.1-dev+abc1234` | Push to `main` / local dev |
| Local dev (no ldflags) | `0.0.0-dev` | `go run` or bare `go build` |

Injected at build time via Go `ldflags`:

```bash
go build -ldflags="-X github.com/doimus/backend/internal/api.Version=0.2.1" ./cmd/doimus
```

---

## IoT Images

Ready-to-flash compressed raw images (`.img.zst`), not ISOs, published as GitHub
Actions artifacts on every push to `main` (7-day retention) and attached to
GitHub Releases for tags. Targets: Raspberry Pi 3B+/4/5 and Orange Pi Zero 2W/3 LTS.

Flash the whole card (never a partition): decompress with `zstd`, then `dd` or
balenaEtcher/Raspberry Pi Imager. The image is built on an Armbian IoT base, so
board-specific kernels, device trees and WiFi/BT firmware are included.

**WiFi on first boot:** the board starts a WiFi access point **`doimus`**
(password **`doimussetup`**) for **15 minutes per boot** (it shuts itself off
afterwards — power-cycle to reopen); connect your phone to it and provision your
home WiFi
through the app (or `curl http://192.168.4.1/scan` and
`POST /configure`). Alternatively, mount the small **`DOIMUS`** FAT32 partition
the board ships with and drop a `wifi.txt` (`ssid=…` / `password=…`) — the board
joins that network on first boot without any app. WiFi credentials are persisted
to `/opt/doimus/data/wifi.conf` and survive reboots. The same partition receives
the board's provisioning log. See [`image-builder/README.md`](./image-builder/README.md).

**Maintenance SSH:** the image ships a `doimus` user (password `doimus`,
change it after first login). Serial console (UART, 115200 baud) is the ultimate
fallback.

The board needs internet on first boot to pull the hub container.

---

## License

Released under the [Apache License 2.0](LICENSE.md).
The Doimus name and logo are trademarks and are not licensed under this license.
Solar position calculations follow the public-domain NOAA Solar Calculator: <https://gml.noaa.gov/grad/solcalc/>.
