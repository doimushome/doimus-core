#!/bin/bash
# DOM-21: Doimus IoT image builder
#
# Builds a flashable ARM64 disk image for Raspberry Pi and Orange Pi Zero 2W
# with Docker CE and Doimus pre-installed. First boot either uses a WiFi
# config file on the boot partition (Armbian first-run) or falls back to BLE
# provisioning — zero config, no screen, no keyboard, no QR code needed.
#
# BASE IMAGE
# ---------
# Instead of building a rootfs from scratch (qemu-debootstrap), this script
# starts from an Armbian IoT image for the target board. Armbian ships the
# correct kernel, device trees, WiFi/BT firmware and NetworkManager for each
# SBC, which the generic Debian kernel does not. We then customize it in place:
# install Docker CE, copy the Doimus files, enable systemd units.
#
# Usage:
#   ./build.sh --binary ../dist/doimus-provision --target rpi [options]
#
# Options:
#   --binary PATH       Path to doimus-provision arm64 binary (required)
#   --target TARGET     Target board: rpi (default), opi
#   --base-image PATH   Path to a pre-downloaded Armbian IoT .img (or .img.xz).
#                       If omitted, the script downloads one (see BASE_URL_*).
#   --output PATH       Output image path (default: doimus-<target>-iot-<date>.img.zst)
#   --help              Show this help
#
# Environment (override download URLs / versions):
#   ARMBIAN_BASE_URL_RPI   Download URL for the RPi Armbian IoT image.
#   ARMBIAN_BASE_URL_OPI   Download URL for the OPi Zero 2W Armbian IoT image.
#   ARMBIAN_BASE_SHA256    Expected SHA-256 of the downloaded image (optional
#                          but recommended for reproducible builds).
#   OPI_BOOTLOADER_URL     Orange Pi Zero 2W bootloader image (.bin.gz) to
#                          patch into the image (fixes non-booting Armbian
#                          U-Boot on some boards). Default: johang.se 2026-12-01.

set -euo pipefail

BINARY=""
TARGET="rpi"
BASE_IMAGE=""
OUTPUT=""

while [[ $# -gt 0 ]]; do
  case "$1" in
    --binary) BINARY="$2"; shift 2 ;;
    --target) TARGET="$2"; shift 2 ;;
    --base-image) BASE_IMAGE="$2"; shift 2 ;;
    --output) OUTPUT="$2"; shift 2 ;;
    --help) grep "^#" "$0" | sed 's/^# \?//'; exit 0 ;;
    *) echo "Unknown: $1"; exit 1 ;;
  esac
done

[ -z "$BINARY" ] && { echo "FATAL: --binary is required"; exit 1; }
[ -f "$BINARY" ] || { echo "FATAL: binary not found: $BINARY"; exit 1; }

case "$TARGET" in
  rpi|opi) ;;
  *) echo "FATAL: unknown target '$TARGET' (use rpi or opi)"; exit 1 ;;
esac

# ── Download strategy ───────────────────────────────────────────────
# Tries several board identifiers / download paths so the default works
# even when one mirror goes down or IoT images have been moved.
# Callers can override via --base-image or ARMBIAN_BASE_URL_RPI / _OPI.

download_base_image() {
  local target="$1" out="$2"
  local urls=()

  case "$target" in
    rpi)
      # RPi IoT minimal images removed from dl.armbian.com for rpi4/rpi5.
      # RPi Zero 2W still has them — use it as the canonical RPi fallback
      # (same arm64 architecture; fits our use case).
      urls=(
        "https://dl.armbian.com/raspberrypizero2w/Trixie_current_minimal"
      )
      ;;
    opi)
      # Orange Pi Zero 2W still has IoT images on the CDN.
      urls=(
        "https://dl.armbian.com/orangepizero2w/Trixie_current_minimal"
        "https://dl.armbian.com/orangepizero2w/trixie_current_minimal"
      )
      ;;
  esac

  local url
  for url in "${urls[@]}"; do
    echo "    Trying $url ..." >&2
    if wget --timeout=30 --tries=3 --show-progress -O "$out" "$url" >/dev/null 2>&1; then
      echo "    OK ($url)" >&2
      return 0
    fi
  done
  echo "FATAL: No Armbian base image found for '$target'." >&2
  echo "       Download one and pass: --base-image <path>" >&2
  exit 1
}

COMPOSE="/builder/files/docker-compose.yml"
[ -f "$COMPOSE" ] || {
  echo "FATAL: compose file not found: $COMPOSE"
  echo "       Bind-mount the hub compose file over /builder/files/docker-compose.yml"
  exit 1
}
OUTPUT="${OUTPUT:-/builder/output/doimus-${TARGET}-iot-$(date +%Y%m%d).img.zst}"

WORK="/builder/work"
mkdir -p "$WORK"
ROOTFS_MNT="$WORK/rootfs"
BOOT_MNT="$WORK/boot"
DISK_IMG="$WORK/disk.img"
trap 'umount "$ROOTFS_MNT/dev/pts" 2>/dev/null || true; umount "$ROOTFS_MNT/dev" 2>/dev/null || true; \
  umount "$ROOTFS_MNT/proc" 2>/dev/null || true; umount "$ROOTFS_MNT/sys" 2>/dev/null || true; \
  umount "$ROOTFS_MNT/boot/doimus" 2>/dev/null || true; umount "$ROOTFS_MNT" 2>/dev/null || true; \
  [ -n "${ROOT_DEV:-}" ] && losetup -d "$ROOT_DEV" 2>/dev/null || true; \
  [ -n "${CONFIG_DEV:-}" ] && losetup -d "$CONFIG_DEV" 2>/dev/null || true; \
  rm -rf "$WORK" 2>/dev/null || true' EXIT

mkdir -p "$ROOTFS_MNT" /builder/output

# ══════════════════════════════════════════════════════════════════
# STEP 1 — Obtain base image (download or use provided)
# ══════════════════════════════════════════════════════════════════

echo "==> [1/5] Obtaining Armbian base image..."

if [ -n "$BASE_IMAGE" ]; then
  [ -f "$BASE_IMAGE" ] || { echo "FATAL: base image not found: $BASE_IMAGE"; exit 1; }
  BASE="$BASE_IMAGE"
  echo "    Using provided: $BASE"
else
  BASE="$WORK/base.img.xz"
  echo "    Downloading for target '$TARGET' ..."
  download_base_image "$TARGET" "$BASE"
fi

# Decompress if needed (check magic bytes, not just extension)
if xz -t "$BASE" 2>/dev/null; then
  echo "    Decompressing xz..."
  DECOMPRESSED="$WORK/base.img"
  xz -d -c "$BASE" > "$DECOMPRESSED"
  BASE="$DECOMPRESSED"
fi
[ -f "$BASE" ] || { echo "FATAL: decompressed image not found"; exit 1; }

# Copy to working disk image (we'll modify this in place)
cp "$BASE" "$DISK_IMG"
echo "    Base image ready: $(ls -lh "$DISK_IMG" | awk '{print $5}')"

# ── Patch Orange Pi Zero 2W bootloader (Armbian U-Boot broken on some boards) ──
# The Armbian-shipped U-Boot for orangepizero2w fails to boot on some boards.
# johang.se publishes a working bootloader; we overwrite the bootloader gap
# (sectors 1 .. partition-1-start minus 1) while keeping our MBR/partition table.
OPI_BOOTLOADER_URL="${OPI_BOOTLOADER_URL:-https://dl.sd-card-images.johang.se/boots/2026-12-01/boot-orange_pi_zero_2w.bin.gz}"
if [ "$TARGET" = "opi" ] && [ -n "$OPI_BOOTLOADER_URL" ] && [ "$OPI_BOOTLOADER_URL" != "none" ]; then
  echo "    Patching OPi bootloader from $OPI_BOOTLOADER_URL ..."
  BOOTLOADER_GZ="$WORK/opi-bootloader.bin.gz"
  BOOTLOADER_BIN="$WORK/opi-bootloader.bin"
  wget --timeout=30 --tries=3 -O "$BOOTLOADER_GZ" "$OPI_BOOTLOADER_URL"
  gzip -dc "$BOOTLOADER_GZ" > "$BOOTLOADER_BIN"
  # Partition 1 starts at this sector; keep sector 0 (MBR/partition table) intact.
  P1_START=$(parted -s "$DISK_IMG" unit s print 2>/dev/null | awk '$1=="1" {gsub(/s/,"",$2); print $2}')
  P1_START="${P1_START:-8192}"
  COUNT=$((P1_START - 1))
  dd if="$BOOTLOADER_BIN" of="$DISK_IMG" bs=512 skip=1 seek=1 count="$COUNT" conv=notrunc status=none
  echo "    Bootloader patched (sectors 1-${COUNT}, kept MBR/partition table)"
fi

# ── Detect which partition holds the root filesystem ──────────────
# Armbian images differ by board:
#   - Orange Pi Zero 2W: partition 1 = ext4 root, partition 2 = small FAT config
#   - Raspberry Pi Zero 2W: partition 1 = FAT boot, partition 2 = ext4 root
# Identify the root by its MBR type (0x83 = Linux/ext) instead of assuming
# partition 1, so the resize/mount logic below works for both layouts.
ROOT_PART=$(python3 - "$DISK_IMG" <<'PY'
import struct, sys
img = sys.argv[1]
with open(img, "rb") as f:
    mbr = f.read(512)
best = (0, 0)  # (size_sectors, part_number)
for i in range(4):
    off = 446 + i * 16
    ptype = mbr[off + 4]
    nsec = struct.unpack("<I", mbr[off + 12:off + 16])[0]
    if ptype == 0x83 and nsec > best[0]:
        best = (nsec, i + 1)
print(best[1] if best[1] else 1)
PY
)
[ -z "$ROOT_PART" ] && ROOT_PART=1
CONFIG_PART=$((ROOT_PART + 1))
echo "    Root partition: $ROOT_PART; config partition: $CONFIG_PART"

# ── Resize image and add a FAT32 config/log partition ────────────
# The Armbian minimal image is ~1.5 GB (too small for Docker). We grow the
# root partition and add a small FAT32 partition at the end so the user can
# (a) pre-configure WiFi from any OS by editing a text file, and (b) read the
# board's boot log from macOS/Windows without a serial console.
TOTAL_MB=4096
CONFIG_MB=64
echo "    Resizing image to ${TOTAL_MB} MB (+${CONFIG_MB} MB config partition)..."
truncate -s "${TOTAL_MB}M" "$DISK_IMG"

ROOT_END_MB=$((TOTAL_MB - CONFIG_MB))
parted -s "$DISK_IMG" resizepart "$ROOT_PART" "${ROOT_END_MB}MiB" 2>/dev/null || true

# Grow the ext4 filesystem to fill its partition.
# We need both e2fsck (to repair) and resize2fs with explicit target size.
RESIZE_START=$(parted -s "$DISK_IMG" unit B print 2>/dev/null | awk -v p="$ROOT_PART" '$1==p {print $2}' | tr -d 'B')
if [ -n "$RESIZE_START" ] && [ "$RESIZE_START" -gt 0 ]; then
  RESIZE_LOOP=$(losetup -f --show -o "$RESIZE_START" --sizelimit "$((ROOT_END_MB * 1024 * 1024 - RESIZE_START))" "$DISK_IMG")
  # First repair any issues, then explicitly resize to full partition size
  e2fsck -f -y "$RESIZE_LOOP" >/dev/null 2>&1 || true
  resize2fs "$RESIZE_LOOP" >/dev/null 2>&1 || true
  losetup -d "$RESIZE_LOOP" 2>/dev/null || true
  echo "    Root partition expanded to ${ROOT_END_MB} MiB"
fi

parted -s "$DISK_IMG" mkpart primary fat32 "${ROOT_END_MB}MiB" 100% 2>/dev/null || true

# Format the new config partition as FAT32 labeled DOIMUS.
CONFIG_START=$(parted -s "$DISK_IMG" unit B print 2>/dev/null | awk -v p="$CONFIG_PART" '$1==p {print $2}' | tr -d 'B')
CONFIG_SIZE=$(parted -s "$DISK_IMG" unit B print 2>/dev/null | awk -v p="$CONFIG_PART" '$1==p {print $4}' | tr -d 'B')
if [ -n "$CONFIG_START" ] && [ "$CONFIG_START" -gt 0 ]; then
  CFG_LOOP=$(losetup -f --show -o "$CONFIG_START" --sizelimit "$CONFIG_SIZE" "$DISK_IMG")
  mkfs.vfat -F32 -n DOIMUS "$CFG_LOOP" >/dev/null 2>&1 || mkfs.vfat -n DOIMUS "$CFG_LOOP" >/dev/null 2>&1 || true
  losetup -d "$CFG_LOOP" 2>/dev/null || true
  echo "    Config partition (FAT32, label DOIMUS) created"
fi

# ══════════════════════════════════════════════════════════════════
# STEP 2 — Mount partitions
# ══════════════════════════════════════════════════════════════════

echo "==> [2/5] Mounting partitions..."

# ROOT_PART is the ext4 root, CONFIG_PART is the FAT32 config/log partition
# we created above. losetup -P is unreliable in containers, so create loop
# devices manually using offsets from parted.
ROOT_START=0
ROOT_SIZE=0
CONFIG_START=0
CONFIG_SIZE=0

PART_INFO=$(parted -s "$DISK_IMG" unit B print 2>/dev/null || true)
echo "$PART_INFO" | awk '/^[ ]*[0-9]/' | while read -r num start end size type fs flags; do
  start=${start%B}
  size=${size%B}
  echo "$num $start $size $fs"
done > "$WORK/parts.txt"

while read -r num start size fs; do
  if [ "$num" = "$ROOT_PART" ]; then
    ROOT_START=$start; ROOT_SIZE=$size
  elif [ "$num" = "$CONFIG_PART" ]; then
    CONFIG_START=$start; CONFIG_SIZE=$size
  fi
done < "$WORK/parts.txt"

if [ "$ROOT_START" -gt 0 ] && [ "$ROOT_SIZE" -gt 0 ]; then
  ROOT_DEV=$(losetup -f --show -o "$ROOT_START" --sizelimit "$ROOT_SIZE" "$DISK_IMG")
  echo "    Root partition: offset=$ROOT_START size=$ROOT_SIZE -> $ROOT_DEV"
else
  echo "FATAL: root (ext4) partition not found"; exit 1
fi

CONFIG_DEV=""
if [ "$CONFIG_START" -gt 0 ] && [ "$CONFIG_SIZE" -gt 0 ]; then
  CONFIG_DEV=$(losetup -f --show -o "$CONFIG_START" --sizelimit "$CONFIG_SIZE" "$DISK_IMG")
  echo "    Config partition: offset=$CONFIG_START size=$CONFIG_SIZE -> $CONFIG_DEV"
fi

mount "$ROOT_DEV" "$ROOTFS_MNT"
mkdir -p "$ROOTFS_MNT/boot/doimus"
if [ -n "${CONFIG_DEV:-}" ]; then
  mount "$CONFIG_DEV" "$ROOTFS_MNT/boot/doimus"
fi
echo "    rootfs ready ($(ls $ROOTFS_MNT | wc -l) top-level entries)"

# ══════════════════════════════════════════════════════════════════
# STEP 3 — Customize rootfs (chroot)
# ══════════════════════════════════════════════════════════════════

echo "==> [3/5] Customizing rootfs..."

QEMU_BIN=$(which qemu-aarch64-static 2>/dev/null || true)
if [ -n "$QEMU_BIN" ] && [ -f "$QEMU_BIN" ]; then
  cp "$QEMU_BIN" "$ROOTFS_MNT/usr/bin/" 2>/dev/null || true
fi

mount --bind /dev "$ROOTFS_MNT/dev" 2>/dev/null || true
mount --bind /dev/pts "$ROOTFS_MNT/dev/pts" 2>/dev/null || true
mount -t proc none "$ROOTFS_MNT/proc" 2>/dev/null || true
mount -t sysfs none "$ROOTFS_MNT/sys" 2>/dev/null || true
# Provide working DNS inside the chroot (resolv.conf may be a symlink to a
# non-existent systemd-resolved stub)
rm -f "$ROOTFS_MNT/etc/resolv.conf"
echo "nameserver 8.8.8.8" > "$ROOTFS_MNT/etc/resolv.conf"
echo "nameserver 8.8.4.4" >> "$ROOTFS_MNT/etc/resolv.conf"

chroot "$ROOTFS_MNT" /bin/bash <<'CHROOT'
set -euo pipefail
export DEBIAN_FRONTEND=noninteractive LC_ALL=C

# Detect package manager (apt for Debian/Ubuntu-based Armbian)
if command -v apt-get >/dev/null 2>&1; then
  PKG=apt-get
elif command -v apt >/dev/null 2>&1; then
  PKG=apt
else
  echo "FATAL: no apt found in Armbian image"; exit 1
fi

$PKG update || true

# ── Docker CE (official repo) ────────────────────────────────────
# Armbian may already have docker.io; replace with Docker CE for compose v2 + buildx.
install -m 0755 -d /etc/apt/keyrings
if [ ! -f /etc/apt/keyrings/docker.asc ]; then
  curl -fsSL https://download.docker.com/linux/debian/gpg \
    -o /etc/apt/keyrings/docker.asc 2>/dev/null || \
  curl -fsSL https://download.docker.com/linux/ubuntu/gpg \
    -o /etc/apt/keyrings/docker.asc
fi
chmod a+r /etc/apt/keyrings/docker.asc

# Determine distro codename for the Docker repo
DISTRO=$(. /etc/os-release && echo "$ID")
CODENAME=$(. /etc/os-release && echo "$VERSION_CODENAME")
echo "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/$DISTRO $CODENAME stable" \
  > /etc/apt/sources.list.d/docker.list

$PKG update
$PKG install -y --no-install-recommends \
    docker-ce docker-ce-cli containerd.io \
    docker-buildx-plugin docker-compose-plugin \
    curl ca-certificates git \
    bluez bluez-tools \
    armbian-firmware \
    hostapd dnsmasq \
    wpasupplicant wireless-tools rfkill iw \
    isc-dhcp-client \
    openssh-server \
    nodejs npm \
    2>/dev/null || $PKG install -y --no-install-recommends \
    docker-ce docker-ce-cli containerd.io \
    docker-buildx-plugin docker-compose-plugin \
    curl ca-certificates git \
    bluez bluez-tools \
    armbian-firmware \
    hostapd dnsmasq \
    wpasupplicant wireless-tools rfkill iw \
    isc-dhcp-client \
    openssh-server \
    nodejs npm || true

$PKG clean
rm -rf /var/lib/apt/lists/*

systemctl enable docker.service 2>/dev/null || true
systemctl enable ssh.service 2>/dev/null || true
# ── WiFi stack: hostapd + dnsmasq + wpa_supplicant (no NetworkManager) ──
# Armbian's minimal image uses systemd-networkd and has no NetworkManager.
# The AW859A (Unisoc UWE5622, sprdwl_ng) driver is tested with hostapd for
# AP mode, so we drive hostapd/dnsmasq/wpa_supplicant directly and keep
# systemd-networkd out of the way for wlan0.
#
# Disable systemd-networkd (it has no wlan0 config anyway, but avoid it
# taking the interface):
rm -f /etc/systemd/system/multi-user.target.wants/systemd-networkd.service 2>/dev/null || true
rm -f /etc/systemd/system/sockets.target.wants/systemd-networkd.socket 2>/dev/null || true
rm -f /etc/systemd/system/dbus-org.freedesktop.network1.service 2>/dev/null || true
rm -f /etc/systemd/system/network-online.target.wants/systemd-networkd-wait-online.service 2>/dev/null || true
# Disable the packaged hostapd/dnsmasq/wpa_supplicant services — the
# provision binary runs its own instances with explicit configs.
rm -f /etc/systemd/system/multi-user.target.wants/hostapd.service 2>/dev/null || true
rm -f /etc/systemd/system/multi-user.target.wants/dnsmasq.service 2>/dev/null || true
rm -f /etc/systemd/system/multi-user.target.wants/wpa_supplicant.service 2>/dev/null || true
rm -f /etc/systemd/system/dbus-fi.w1.wpa_supplicant1.service 2>/dev/null || true
# hostapd reads DAEMON_CONF from here when started as a service; we also point
# at our config for any manual start.
mkdir -p /etc/hostapd /etc/dnsmasq.d
printf 'DAEMON_CONF="/etc/hostapd/doimus.conf"\n' > /etc/default/hostapd
CHROOT

# ── Doimus files ─────────────────────────────────────────────────

echo "==> Installing Doimus..."

cp "$BINARY" "$ROOTFS_MNT/usr/local/bin/doimus-provision"
chmod 755 "$ROOTFS_MNT/usr/local/bin/doimus-provision"

# WiFi client script (runs on boot to connect using persisted credentials)
cp /builder/files/doimus-wifi.sh "$ROOTFS_MNT/usr/local/bin/doimus-wifi.sh"
chmod 755 "$ROOTFS_MNT/usr/local/bin/doimus-wifi.sh"

# Time-sync gate (runs before docker compose; the board has no RTC)
cp /builder/files/doimus-wait-timesync.sh "$ROOTFS_MNT/usr/local/bin/doimus-wait-timesync.sh"
chmod 755 "$ROOTFS_MNT/usr/local/bin/doimus-wait-timesync.sh"

# Rootfs auto-expander (first boot: grows root to fill the flashed card)
cp /builder/files/doimus-expand-rootfs.sh "$ROOTFS_MNT/usr/local/bin/doimus-expand-rootfs.sh"
chmod 755 "$ROOTFS_MNT/usr/local/bin/doimus-expand-rootfs.sh"

mkdir -p "$ROOTFS_MNT/etc/systemd/system/"
cp /builder/files/doimus-provision.service "$ROOTFS_MNT/etc/systemd/system/"
cp /builder/files/doimus-docker.service "$ROOTFS_MNT/etc/systemd/system/"
cp /builder/files/doimus-expand-rootfs.service "$ROOTFS_MNT/etc/systemd/system/"
cp /builder/files/doimus-wifi.service "$ROOTFS_MNT/etc/systemd/system/"
cp /builder/files/doimus-poweroff.path "$ROOTFS_MNT/etc/systemd/system/"
cp /builder/files/doimus-poweroff.service "$ROOTFS_MNT/etc/systemd/system/"
cp /builder/files/doimus-ssh-sync.path "$ROOTFS_MNT/etc/systemd/system/"
cp /builder/files/doimus-ssh-sync.service "$ROOTFS_MNT/etc/systemd/system/"
cp /builder/files/doimus-ssh-sync.timer "$ROOTFS_MNT/etc/systemd/system/"
cp /builder/files/doimus-update.path "$ROOTFS_MNT/etc/systemd/system/"
cp /builder/files/doimus-update.service "$ROOTFS_MNT/etc/systemd/system/"
cp /builder/files/doimus-update.timer "$ROOTFS_MNT/etc/systemd/system/"
# Persistent journal: keep enough history for crash/post-freeze diagnosis
# instead of rolling over at the default 20 MiB.
mkdir -p "$ROOTFS_MNT/etc/systemd/journald.conf.d"
cp /builder/files/journald-doimus.conf "$ROOTFS_MNT/etc/systemd/journald.conf.d/10-doimus.conf"
# SSH exposure reconciler (runs on boot and on every toggle from the app)
mkdir -p "$ROOTFS_MNT/usr/local/bin"
cp /builder/files/doimus-ssh-sync.sh "$ROOTFS_MNT/usr/local/bin/doimus-ssh-sync.sh"
chmod 755 "$ROOTFS_MNT/usr/local/bin/doimus-ssh-sync.sh"
# Hub updater (applies an update requested from the app's Hub updates screen)
cp /builder/files/doimus-update.sh "$ROOTFS_MNT/usr/local/bin/doimus-update.sh"
chmod 755 "$ROOTFS_MNT/usr/local/bin/doimus-update.sh"
# WiFi AP configs (hostapd + dnsmasq)
mkdir -p "$ROOTFS_MNT/etc/hostapd" "$ROOTFS_MNT/etc/dnsmasq.d"
cp /builder/files/hostapd.conf "$ROOTFS_MNT/etc/hostapd/doimus.conf"
cp /builder/files/dnsmasq.conf "$ROOTFS_MNT/etc/dnsmasq.d/doimus.conf"
printf 'DAEMON_CONF="/etc/hostapd/doimus.conf"\n' > "$ROOTFS_MNT/etc/default/hostapd"

# first-boot.sh — adapt for Armbian: check if WiFi already configured
mkdir -p "$ROOTFS_MNT/usr/lib/doimus/"
cp /builder/files/first-boot.sh "$ROOTFS_MNT/usr/lib/doimus/first-boot.sh"
chmod 755 "$ROOTFS_MNT/usr/lib/doimus/first-boot.sh"

# Armbian first-boot service (if not already present, create our own)
cat > "$ROOTFS_MNT/etc/systemd/system/doimus-firstboot.service" <<'SERVICE'
[Unit]
Description=Doimus first-boot initialization
After=bluetooth.target network.target
Before=doimus-provision.service

[Service]
Type=oneshot
ExecStart=/usr/lib/doimus/first-boot.sh
RemainAfterExit=yes

[Install]
WantedBy=multi-user.target
SERVICE

# Enable Doimus services
ln -sf /etc/systemd/system/doimus-firstboot.service \
  "$ROOTFS_MNT/etc/systemd/system/multi-user.target.wants/doimus-firstboot.service" 2>/dev/null || true
ln -sf /etc/systemd/system/doimus-expand-rootfs.service \
  "$ROOTFS_MNT/etc/systemd/system/multi-user.target.wants/doimus-expand-rootfs.service" 2>/dev/null || true
ln -sf /etc/systemd/system/doimus-provision.service \
  "$ROOTFS_MNT/etc/systemd/system/multi-user.target.wants/doimus-provision.service" 2>/dev/null || true
ln -sf /etc/systemd/system/doimus-docker.service \
  "$ROOTFS_MNT/etc/systemd/system/multi-user.target.wants/doimus-docker.service" 2>/dev/null || true
ln -sf /etc/systemd/system/doimus-wifi.service \
  "$ROOTFS_MNT/etc/systemd/system/multi-user.target.wants/doimus-wifi.service" 2>/dev/null || true
ln -sf /etc/systemd/system/doimus-poweroff.path \
  "$ROOTFS_MNT/etc/systemd/system/multi-user.target.wants/doimus-poweroff.path" 2>/dev/null || true
ln -sf /etc/systemd/system/doimus-ssh-sync.path \
  "$ROOTFS_MNT/etc/systemd/system/multi-user.target.wants/doimus-ssh-sync.path" 2>/dev/null || true
# Timer-based fallback: polls every 30s in case inotify (path unit) doesn't fire
# across the Docker bind mount.
ln -sf /etc/systemd/system/doimus-ssh-sync.timer \
  "$ROOTFS_MNT/etc/systemd/system/timers.target.wants/doimus-ssh-sync.timer" 2>/dev/null || true
# Update request watcher: path unit for immediacy, timer as the inotify
# fallback across the Docker bind mount.
ln -sf /etc/systemd/system/doimus-update.path \
  "$ROOTFS_MNT/etc/systemd/system/multi-user.target.wants/doimus-update.path" 2>/dev/null || true
ln -sf /etc/systemd/system/doimus-update.timer \
  "$ROOTFS_MNT/etc/systemd/system/timers.target.wants/doimus-update.timer" 2>/dev/null || true
# The boot-time sync applies the persisted SSH choice before the watcher takes
# over, and reports the state back so a fresh board shows off rather than unknown.
ln -sf /etc/systemd/system/doimus-ssh-sync.service \
  "$ROOTFS_MNT/etc/systemd/system/multi-user.target.wants/doimus-ssh-sync.service" 2>/dev/null || true

# ── Time sync ────────────────────────────────────────────────────
# The board has no RTC: it boots at the fake-hwclock timestamp and NTP can only
# sync once WiFi is up. Retry quickly after the link appears so
# doimus-wait-timesync.sh rarely has to wait.
mkdir -p "$ROOTFS_MNT/etc/systemd/timesyncd.conf.d"
printf '[Time]\nConnectionRetrySec=5\n' > "$ROOTFS_MNT/etc/systemd/timesyncd.conf.d/doimus.conf"
# Seed fake-hwclock with the build time instead of the base image's timestamp,
# so even before NTP syncs the clock is only as stale as the image itself.
date -u '+%Y-%m-%d %H:%M:%S' > "$ROOTFS_MNT/etc/fake-hwclock.data" 2>/dev/null || true

# Data directory (owned by uid 1000 — the hub container)
mkdir -p "$ROOTFS_MNT/opt/doimus/data"
chown 1000:1000 "$ROOTFS_MNT/opt/doimus/data" 2>/dev/null || true
mkdir -p "$ROOTFS_MNT/var/lib/doimus-provision"

# Compose file
mkdir -p "$ROOTFS_MNT/opt/doimus"
cp "$COMPOSE" "$ROOTFS_MNT/opt/doimus/docker-compose.yml"

# Pre-load the Docker image so the board doesn't need registry access on first
# boot. Required: a board that must pull at boot races NTP (no RTC → stale
# clock → TLS "certificate is not yet valid"), and anonymous ghcr pulls are
# rate-limited anyway.
if [ ! -f /builder/image/doimus-core.tar ]; then
  echo "FATAL: /builder/image/doimus-core.tar is missing." >&2
  echo "       Mount the arm64 hub image tarball (docker save doimus-core:local) at" >&2
  echo "       /builder/image/doimus-core.tar — see image-builder/README.md." >&2
  exit 1
fi
cp /builder/image/doimus-core.tar "$ROOTFS_MNT/opt/doimus/doimus-core.tar"
echo "Docker image pre-loaded"

# Hostname
echo "doimus" > "$ROOTFS_MNT/etc/hostname"

# ── Maintenance user with default password ────────────────────────
# Create a 'doimus' user with sudo, password 'doimus' (change after first login).
# This ensures the board is accessible for maintenance without SSH keys.
chroot "$ROOTFS_MNT" /bin/bash -c '
  if ! id doimus >/dev/null 2>&1; then
    useradd -m -s /bin/bash -G sudo,docker doimus 2>/dev/null || useradd -m -s /bin/bash doimus
  fi
  # Set default password: doimus
  echo "doimus:doimus" | chpasswd
  mkdir -p /home/doimus/.ssh
  chmod 700 /home/doimus/.ssh
  chown -R doimus:doimus /home/doimus/.ssh
' 2>/dev/null || true

# ── SSH: enable password auth (default password is doimus/doimus) ──
if [ -f "$ROOTFS_MNT/etc/ssh/sshd_config" ]; then
  sed -i 's/^#*PasswordAuthentication.*/PasswordAuthentication yes/' "$ROOTFS_MNT/etc/ssh/sshd_config"
  sed -i 's/^#*PubkeyAuthentication.*/PubkeyAuthentication yes/' "$ROOTFS_MNT/etc/ssh/sshd_config"
  grep -q '^PasswordAuthentication' "$ROOTFS_MNT/etc/ssh/sshd_config" || echo "PasswordAuthentication yes" >> "$ROOTFS_MNT/etc/ssh/sshd_config"
  grep -q '^PubkeyAuthentication' "$ROOTFS_MNT/etc/ssh/sshd_config" || echo "PubkeyAuthentication yes" >> "$ROOTFS_MNT/etc/ssh/sshd_config"
fi

# ── Disable Armbian's interactive first-run wizard ────────────────
# Armbian's first-run uses /root/.not_logged_in_yet. If it exists, Armbian
# runs an interactive wizard that blocks boot. We create the user ourselves,
# so remove the file to skip the wizard.
rm -f "$ROOTFS_MNT/root/.not_logged_in_yet" 2>/dev/null || true
# Also mask any first-run services
for svc in armbian-firstboot armbian-firstrun armbian-first-run armbian-ram-logging; do
  rm -f "$ROOTFS_MNT/etc/systemd/system/multi-user.target.wants/${svc}.service" 2>/dev/null || true
  rm -f "$ROOTFS_MNT/lib/systemd/system/${svc}.service" 2>/dev/null || true
done
mkdir -p "$ROOTFS_MNT/etc/systemd/system"
for svc in armbian-firstboot armbian-firstrun armbian-first-run; do
  ln -sf /dev/null "$ROOTFS_MNT/etc/systemd/system/${svc}.service" 2>/dev/null || true
done
# We expand the root partition ourselves (armbian-resize-filesystem refuses
# when the config partition sits after root), so keep the stock resize service out.
rm -f "$ROOTFS_MNT/etc/systemd/system/multi-user.target.wants/armbian-resize-filesystem.service" 2>/dev/null || true
ln -sf /dev/null "$ROOTFS_MNT/etc/systemd/system/armbian-resize-filesystem.service" 2>/dev/null || true

# ── Bake a template for Armbian first-run (optional WiFi pre-config) ──
# Users can create /root/.not_logged_in_yet on the SD card before first boot
# to pre-configure WiFi, user, timezone, etc. via Armbian's mechanism.
# See image-builder/README.md for details.
mkdir -p "$ROOTFS_MNT/boot"
cat > "$ROOTFS_MNT/boot/doimus-first-run-template.txt" <<'TEMPLATE'
# Doimus: Armbian first-run template
# To use: copy this file to /root/.not_logged_in_yet on the SD card before first boot.
# Armbian will read it and apply the settings automatically.

PRESET_NET_CHANGE_DEFAULTS=1
PRESET_NET_WIFI_ENABLED=0
PRESET_NET_WIFI_SSID=
PRESET_NET_WIFI_KEY=
PRESET_NET_WIFI_COUNTRYCODE=
PRESET_CONNECT_WIRELESS=n

PRESET_ROOT_PASSWORD=doimus
PRESET_USER_NAME=doimus
PRESET_USER_PASSWORD=doimus
PRESET_DEFAULT_LOCALE=en_US.UTF-8
PRESET_TIMEZONE=UTC
TEMPLATE
echo "    Baked doimus-first-run-template.txt"

# ── Config/log partition (FAT32, label DOIMUS) ───────────────────
# Mounted at /boot/doimus on the board. Holds a WiFi config file the user can
# drop in from any OS, and receives the board's boot log so it can be read
# from macOS/Windows without a serial console.
if [ -d "$ROOTFS_MNT/boot/doimus" ]; then
  cat > "$ROOTFS_MNT/boot/doimus/README.txt" <<'CFGREADME'
Doimus configuration partition
==============================

This FAT32 partition is readable and writable from any computer.

WIFI.TXT
  To join your WiFi without the setup app, put a file named wifi.txt here
  with two lines:

      ssid=YourNetworkName
      password=YourWiFiPassword

  The board reads it on first boot and joins that network. Delete the file
  afterwards.

BOOT-DEBUG.LOG
  The board writes its first-boot log here. If the "doimus" WiFi access
  point never appears, check this file.

PROVISION.LOG
  While in setup mode, the provisioning service logs everything here:
  the hostapd config it is running, the Wi-Fi diagnostics, and hostapd's
  own output (including why a phone failed to join the "doimus" network).
  Re-mount the SD card and read this file to debug a failed setup.
CFGREADME

  cat > "$ROOTFS_MNT/boot/doimus/wifi.txt.example" <<'WIFIEXAMPLE'
ssid=YourNetworkName
password=YourWiFiPassword
WIFIEXAMPLE
  echo "    Wrote config partition contents"
fi

# Mount the config partition at /boot/doimus on the board (by label).
if [ -f "$ROOTFS_MNT/etc/fstab" ]; then
  grep -q "LABEL=DOIMUS" "$ROOTFS_MNT/etc/fstab" || \
    echo "LABEL=DOIMUS  /boot/doimus  vfat  defaults,noatime,nofail,uid=0,gid=0,umask=0022  0  2" >> "$ROOTFS_MNT/etc/fstab"
else
  printf "LABEL=DOIMUS  /boot/doimus  vfat  defaults,noatime,nofail,uid=0,gid=0,umask=0022  0  2\n" > "$ROOTFS_MNT/etc/fstab"
fi
echo "    Added /boot/doimus to fstab"

# ══════════════════════════════════════════════════════════════════
# STEP 4 — Cleanup & unmount
# ══════════════════════════════════════════════════════════════════

echo "==> [4/5] Cleaning up..."

# Remove qemu binary from rootfs
rm -f "$ROOTFS_MNT/usr/bin/qemu-aarch64-static" 2>/dev/null || true

# Unmount (best effort, sync first)
sync
umount "$ROOTFS_MNT/dev/pts" 2>/dev/null || true
umount "$ROOTFS_MNT/dev" 2>/dev/null || true
umount "$ROOTFS_MNT/proc" 2>/dev/null || true
umount "$ROOTFS_MNT/sys" 2>/dev/null || true
umount "$ROOTFS_MNT/boot/doimus" 2>/dev/null || true
sync
umount "$ROOTFS_MNT" 2>/dev/null || true
sync
[ -n "${ROOT_DEV:-}" ] && losetup -d "$ROOT_DEV" 2>/dev/null || true
[ -n "${CONFIG_DEV:-}" ] && losetup -d "$CONFIG_DEV" 2>/dev/null || true

# ══════════════════════════════════════════════════════════════════
# STEP 5 — Compress
# ══════════════════════════════════════════════════════════════════

echo "==> [5/5] Compressing..."

mkdir -p "$(dirname "$OUTPUT")"
zstd -T0 -19 -f -o "$OUTPUT" "$DISK_IMG"

echo ""
echo "==> Done: $OUTPUT"
echo "    Size: $(ls -lh "$OUTPUT" | awk '{print $5}')"
echo ""
echo "    Flash (write to the whole card, not a partition):"
echo "      zstd -d $OUTPUT -o doimus-${TARGET}-iot.img"
echo "      Linux: lsblk          -> sudo dd if=doimus-${TARGET}-iot.img of=/dev/sdX bs=4M conv=fsync status=progress"
echo "      macOS: diskutil list  -> diskutil unmountDisk /dev/diskN"
echo "                               sudo dd if=doimus-${TARGET}-iot.img of=/dev/rdiskN bs=4m"
echo ""
echo "    WiFi at flash time: edit armbian_first_run.txt on the boot partition"
echo "    before first boot. See image-builder/README.md for details."
echo "    BLE provisioning is the fallback if no WiFi config file is present."