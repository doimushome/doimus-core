#!/bin/bash
set -uo pipefail

CFG_DIR="/boot/doimus"
LOG="$CFG_DIR/boot-debug.log"
SENTINEL="/var/lib/doimus-provision/provisioned"
SENTINEL_BAK="/opt/doimus/data/provisioned"

mkdir -p "$CFG_DIR" 2>/dev/null || true
if { [ -d "$CFG_DIR" ] && touch "$LOG" 2>/dev/null; }; then
  exec > >(tee -a "$LOG") 2>&1
fi

log() { echo "$(date '+%Y-%m-%d %H:%M:%S') $*"; }

log "=== Doimus first-boot ==="

# Already provisioned (normal boot): doimus-wifi.service owns the WiFi join
# and doimus-docker.service owns the hub. In particular do NOT stop Docker
# here — that would kill the hub's daemon mid-boot. (ensureAP inside the
# provision binary stops Docker itself, and only when it actually brings up
# the setup AP.)
if [ -f "$SENTINEL" ] || [ -f "$SENTINEL_BAK" ]; then
  log "already provisioned, skipping"
  exit 0
fi

# Ensure wireless driver is loaded.
modprobe sprdwl_ng 2>/dev/null || true
rfkill unblock wifi 2>/dev/null || true

# Find wireless interface.
IFACE=""
for w in /sys/class/net/*/wireless; do
  [ -e "$w" ] || continue
  IFACE=$(basename "$(dirname "$w")")
  break
done
log "wireless interface: ${IFACE:-none}"

mkdir -p /opt/doimus/data
chown 1000:1000 /opt/doimus/data

# Start provision service (AP mode). It stops Docker itself before hostapd
# if it needs to bring the setup AP up.
if ! systemctl start --no-block doimus-provision.service; then
  log "failed to start doimus-provision.service"
  exit 1
fi
exit 0
