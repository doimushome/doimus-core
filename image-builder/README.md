# DOM-21: Doimus IoT Image Builder

Builds flashable ARM64 **disk images** (not ISOs) for Raspberry Pi and Orange Pi
Zero 2W with Docker CE and Doimus pre-installed. First boot runs in Wi-Fi AP
setup mode — zero config, no screen, no keyboard, no QR code needed.

The rootfs is Debian 12 (bookworm), built once and shared across targets; only
the kernel, bootloader and boot partition layout differ per board.

## Prerequisites

- Docker (for the builder image)
- ARM64 cross-compiler: `aarch64-linux-gnu-gcc` (for building `doimus-provision`)
  - macOS: `brew install aarch64-unknown-linux-gnu-gcc`
  - Debian/Ubuntu: `apt install gcc-aarch64-linux-gnu`

## Usage

```bash
# Step 1: Build the doimus-provision binary
make provision-binary

# Step 2: Build the image builder Docker image
make image-builder

# Step 3: Build the IoT image for one board
# (downloads Armbian IoT image automatically; use BASE_IMAGE= to use a local one)
make image-build                 # defaults to IMAGE_TARGET=rpi
make image-build IMAGE_TARGET=opi

# Use a pre-downloaded Armbian image:
make image-build IMAGE_TARGET=opi BASE_IMAGE=/path/to/armbian.img

# …or both at once
make image-build-all
```

Or step-by-step with Docker directly:

```bash
make provision-binary
# Export the arm64 hub image the board will run (required — see below)
docker buildx build --platform linux/arm64 -t doimus-core:local \
  --output type=docker,dest=dist/doimus-core.tar --target prod \
  -f backend/Dockerfile .
docker build -t doimus-image-builder image-builder/
docker run --privileged \
  -v $(pwd)/dist:/builder/output \
  -v $(pwd)/dist/doimus-provision:/builder/binary/doimus-provision:ro \
  -v $(pwd)/dist/doimus-core.tar:/builder/image/doimus-core.tar:ro \
  -v $(pwd)/docker-compose.prod.yml:/builder/files/docker-compose.yml:ro \
  --rm doimus-image-builder \
  --target rpi \
  --binary /builder/binary/doimus-provision \
  --output /builder/output/doimus-rpi-iot-$(date +%Y%m%d).img.zst
```

Output: `dist/doimus-<target>-iot-<date>.img.zst`

Two host mounts are **required**: no compose file is baked into the builder
image, so the hub stack in the disk image is exactly the `docker-compose.prod.yml`
at the repo root, and `dist/doimus-core.tar` is the preloaded hub container
(image tag `doimus-core:local`) that `doimus-docker.service` loads on first boot.
The build fails early if either is missing — a board that has to pull the hub
from GHCR can hit TLS/clock or rate-limit failures before it ever serves.
Order the `docker build` before it — otherwise the builder fails with
`FATAL: compose file not found`.

## Flash

See [Flashing](../README.md#flashing) in the root README.

## What's in the image

| Component | Location |
|---|---|
| Base OS | Armbian IoT (board-specific kernel, DTBs, WiFi/BT firmware) |
| Docker CE + compose/buildx plugins | Official Docker apt repo |
| doimus-provision service | `/usr/local/bin/doimus-provision` (WiFi AP provisioning) |
| WiFi AP provisioning (systemd) | `doimus-provision.service` |
| Doimus Hub (systemd) | `doimus-docker.service` |
| Preloaded hub container | `/opt/doimus/doimus-core.tar` (loaded on first start, then removed) |
| Time-sync gate | `/usr/local/bin/doimus-wait-timesync.sh` (waits for NTP before the hub starts) |
| Rootfs auto-expand | `/usr/local/bin/doimus-expand-rootfs.sh` (first boot: grows root to fill the card, then reboots once) |
| Docker Compose stack | `/opt/doimus/docker-compose.yml` |
| Data directory | `/opt/doimus/data` (owned by uid 1000 — the hub container writes here) |
| First-boot script | `/usr/lib/doimus/first-boot.sh` |
| Maintenance user | `doimus` (sudo, SSH key auth only, password locked) |

## Base OS: Armbian IoT

The image is built on top of an **Armbian IoT** image for the target board. Armbian ships
the correct kernel, device trees, WiFi/BT firmware and NetworkManager for each SBC — things
the generic Debian kernel does not provide reliably. This avoids the hardware compatibility
problems (missing WiFi drivers, broken Bluetooth, wrong device trees) that the previous
from-scratch debootstrap approach had.

The build script downloads the Armbian IoT image, mounts it, and customizes it in place
(install Docker CE, copy Doimus files, enable systemd units). Pass `--base-image` to use a
pre-downloaded image instead of downloading.

## WiFi provisioning

On first boot, the board creates a WiFi access point (hostapd + dnsmasq):
- **SSID:** `doimus`
- **Password:** `doimussetup` (WPA2 requires at least 8 characters)
- **Board address on the AP:** `192.168.4.1`
- **Window:** the AP is up for **15 minutes per boot**, then it shuts down (the
  passphrase is fixed and public, so it is not left on air indefinitely).
  Power-cycle the hub to reopen the window.

1. Open the Doimus mobile app on your phone.
2. The app will prompt you to connect to the "doimus" WiFi network.
3. Once connected, select your home WiFi network and enter its password.
4. The board connects to your WiFi and the app proceeds to pairing.

The board **drops the setup AP as soon as it receives your credentials** (before it
even joins your network), so your phone returns to its normal Wi-Fi on its own. If it
stays on `doimus`, switch back in Wi-Fi Settings. If the credentials are wrong the AP
comes back up for a retry.

No BLE, no serial console, no pre-configuration needed — just flash and boot.

### Simplest path: wifi.txt on the DOIMUS partition

The image ships a small FAT32 partition labelled **DOIMUS**, mounted at
`/boot/doimus`. Drop a `wifi.txt` there before first boot and the board joins that
network in station mode — no access point, no app:

```
ssid=YourNetworkName
password=YourWiFiPassword
```

The board also writes its provisioning log (`boot-debug.log`, `provision.log`) to
this partition, so it can be read from any computer.

### Manual test (no app)

With a phone or laptop connected to the "doimus" access point:

```bash
curl http://192.168.4.1/scan
curl -X POST http://192.168.4.1/configure \
  -H 'Content-Type: application/json' \
  -d '{"ssid":"YourWiFi","password":"yourpass"}'
```

### Debugging

Read `boot-debug.log` and `provision.log` from the **DOIMUS** partition, or over
serial console (UART, 115200 baud):

```bash
systemctl status doimus-provision.service
journalctl -u doimus-provision.service -n 50
iw dev
iw list | sed -n '/Supported interface modes/,/^$/p'
rfkill list
```

### Pre-configuring WiFi (optional)

The recommended way is `wifi.txt` on the DOIMUS partition (see above). Armbian's
interactive first-run wizard is disabled in this image, so the board always boots
straight into either the wifi.txt path or the access-point path.

## Default credentials

The image ships with a default maintenance user:
- **Username:** `doimus`
- **Password:** `doimus`

SSH is enabled with password authentication. Connect with:
```bash
ssh doimus@<board-ip>
# password: doimus
```

**Change the password after first login:**
```bash
passwd
```

## Maintenance SSH access

- SSH is enabled by default (password auth **enabled** with default `doimus`/`doimus`).
- Inject your SSH public key via `armbian_first_run.txt` (`PRESET_SSH_PUB_KEY=...`) for passwordless access.
- Serial console (UART) is the ultimate fallback if SSH is unavailable.
- Use `make pi-shell` (SSH) or `make pi-pin` to interact with the hub.

## Customizing before first boot

The boot partition contains `armbian_first_run.txt` with default settings. Edit it before
first boot to customize WiFi, SSH key, user, timezone, etc.:

```
PRESET_ROOT_PASSWORD=doimus
PRESET_USER_NAME=doimus
PRESET_USER_PASSWORD=doimus
PRESET_DEFAULT_LOCALE=en_US.UTF-8
PRESET_TIMEZONE=UTC

# WiFi (leave blank for AP provisioning via mobile app)
PRESET_WIFI_SSID=
PRESET_WIFI_KEY=
PRESET_WIFI_COUNTRYCODE=

# SSH public key (optional, for passwordless access)
PRESET_SSH_PUB_KEY=
```

The boot partition is ext4 (single partition on Armbian OPi). To edit from macOS, use
ext4fuse or a Linux VM. Or connect via SSH after boot and edit `/boot/armbian_first_run.txt`.

## Storage: first-boot root expansion

The image is kept small (~4 GB root partition) so it downloads quickly. On first
boot the board fills the rest of the flashed card automatically:

- `doimus-expand-rootfs.service` copies the small **DOIMUS** config partition to
  the end of the card, grows the root partition up to it, and reboots once so
  the kernel reads the new table.
- On the next boot it runs `resize2fs` (online) and records the result, so it
  never runs again.

A card barely larger than the image (no meaningful tail) is left as-is. The
layout is detected from the running disk, so it works for both board layouts
(Orange Pi: p1 root + p2 config; Raspberry Pi: p1 boot + p2 root + p3 config).

## Boot sequence

1. Board powers on, Debian boots
2. `doimus-firstboot.service` runs → diagnostics only; on an already-provisioned boot it exits immediately (and never touches Docker)
3. `doimus-wifi.service` runs → `doimus-wifi.sh` joins the persisted network (`/boot/doimus/wifi.txt` if present, else `/opt/doimus/data/wifi.conf`) and, only after the join is verified (associated + DHCP lease), writes the provision sentinel
4. `doimus-provision.service` starts → checks sentinel
   - Sentinel exists: exits immediately (normal boot)
   - No sentinel: brings up the "doimus" WiFi AP — failed joins clear any previous sentinel, so changed or invalid credentials re-arm setup instead of leaving the hub stranded
5. Mobile app finds the "doimus" WiFi AP and connects to it
6. User selects WiFi → provision saves the credentials and reboots (it never joins in-session: this radio does not associate AP→client reliably)
7. Next boot: `doimus-wifi.sh` joins and verifies, writes the sentinel
8. `doimus-docker.service` waits (bounded) for NTP sync (no RTC: the clock
   starts at fake-hwclock, so TLS would reject certs as "not yet valid"),
   loads Docker image from tarball → `docker compose up -d` with retry
9. Hub is now running — pair with PIN (retrieve via `make pi-pin`)
