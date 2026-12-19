#!/bin/bash
# doimus-wifi.sh — connect to WiFi using persisted credentials.
# Runs on every boot via doimus-wifi.service, before doimus-provision.service
# and doimus-docker.service.
# Reads /opt/doimus/data/wifi.conf (written by the provision binary on
# successful /configure, or copied from /boot/doimus/wifi.txt).
# This is the only component that joins WiFi: doimus-provision never joins
# (it is AP-only + save-and-reboot). On a verified join (associated + DHCP
# lease) it writes the provision sentinel — "provisioned" means "joined and
# verified", not "credentials received".
set -uo pipefail

WIFI_CONF="/opt/doimus/data/wifi.conf"
BOOT_WIFI="/boot/doimus/wifi.txt"
CFG_DIR="/boot/doimus"

log() {
  local line
  line="$(date '+%Y-%m-%d %H:%M:%S') doimus-wifi: $*"
  echo "$line"
  # Mirror to the FAT config partition: journald does not survive the boot on
  # this board, and a failed join must be diagnosable by re-mounting the SD
  # card — same contract as boot-debug.log / provision.log.
  [ -d "$CFG_DIR" ] && echo "$line" >> "$CFG_DIR/boot-debug.log" 2>/dev/null
}

# A marker from an earlier successful join must not hide a changed or broken
# network configuration. If this boot cannot verify Wi-Fi, provisioning can
# restore the setup AP instead of treating stale state as success.
if [ -f /var/lib/doimus-provision/provisioned ] || [ -f /opt/doimus/data/provisioned ]; then
    if ! rm -f /var/lib/doimus-provision/provisioned /opt/doimus/data/provisioned; then
        log "failed to clear stale provision sentinel"
        exit 1
    fi
    log "cleared previous provision sentinel; verifying WiFi"
fi

# wifi.txt on the FAT32 partition takes precedence: the user can edit it
# from any OS, so copy it over the persisted config if it exists.
if [ -f "$BOOT_WIFI" ]; then
    if ! cmp -s "$BOOT_WIFI" "$WIFI_CONF" 2>/dev/null; then
        if ! cp "$BOOT_WIFI" "$WIFI_CONF" || ! chmod 600 "$WIFI_CONF"; then
            log "failed to update wifi.conf from wifi.txt"
            exit 1
        fi
        log "updated wifi.conf from wifi.txt"
    fi
fi

if [ ! -f "$WIFI_CONF" ]; then
    log "no WiFi config found, skipping"
    exit 0
fi

SSID=$(grep '^ssid=' "$WIFI_CONF" 2>/dev/null | head -1 | cut -d= -f2-)
PASSWORD=$(grep '^password=' "$WIFI_CONF" 2>/dev/null | head -1 | cut -d= -f2-)

if [ -z "$SSID" ]; then
    log "no SSID in WiFi config, skipping"
    exit 0
fi

# The sprdwl_ng module is loaded by aw859a-wifi.service, but this service has
# no ordering against it in Armbian and runs right after local-fs.target —
# the join used to race the module load, find no wireless interface in
# /sys/class/net, and exit silently (the board then booted into setup-AP mode
# without ever attempting the join). Load the module ourselves and wait for
# the interface, same as the provision binary does.
modprobe sprdwl_ng 2>/dev/null || true
IFACE=""
for _ in $(seq 1 30); do
    for w in /sys/class/net/*/wireless; do
        [ -e "$w" ] || continue
        IFACE=$(basename "$(dirname "$w")")
        break
    done
    [ -n "$IFACE" ] && break
    sleep 2
done

if [ -z "$IFACE" ]; then
    log "no wireless interface found after 60s"
    exit 1
fi

# The Unisoc marlin firmware needs a moment after the interface appears
# (dmesg: "marlin download finished" ~2s after the module loads). Starting
# the supplicant against a half-initialized radio fails driver init.
sleep 2

log "connecting to '$SSID' on $IFACE..."

# Stop any leftover supplicant from a previous attempt.
pkill -x wpa_supplicant 2>/dev/null || true
sleep 0.5

# Build wpa_supplicant config.
if [ -z "$PASSWORD" ]; then
    cat > /run/doimus-wpa.conf <<EOF
ctrl_interface=DIR=/run/wpa_supplicant GROUP=root
network={
    ssid="$SSID"
    key_mgmt=NONE
}
EOF
else
    if ! wpa_passphrase "$SSID" "$PASSWORD" > /tmp/wpa_block.txt 2>/dev/null; then
        log "wpa_passphrase failed"
        rm -f /tmp/wpa_block.txt
        exit 1
    fi
    {
        echo "ctrl_interface=DIR=/run/wpa_supplicant GROUP=root"
        cat /tmp/wpa_block.txt
    } > /run/doimus-wpa.conf
    rm -f /tmp/wpa_block.txt
fi

mkdir -p /run/wpa_supplicant
ip link set "$IFACE" up
sleep 1

# Start the supplicant; retry once — a driver still settling can fail the
# first init.
if ! wpa_supplicant -B -i "$IFACE" -c /run/doimus-wpa.conf; then
    log "wpa_supplicant failed to start, retrying in 3s..."
    sleep 3
    if ! wpa_supplicant -B -i "$IFACE" -c /run/doimus-wpa.conf; then
        log "wpa_supplicant failed to start"
        exit 1
    fi
fi

# Wait for association (up to 30s).
for i in $(seq 1 15); do
    if iw dev "$IFACE" link 2>/dev/null | grep -q "Connected to"; then
        break
    fi
    sleep 2
done

if ! iw dev "$IFACE" link 2>/dev/null | grep -q "Connected to"; then
    log "failed to associate with '$SSID'"
    pkill -x wpa_supplicant 2>/dev/null || true
    exit 1
fi

log "associated with '$SSID'"

# Obtain DHCP lease.
dhclient -1 -v "$IFACE" 2>/dev/null || true

# Wait for a non-link-local IP (up to 30s).
for i in $(seq 1 15); do
    IP=$(ip -4 addr show "$IFACE" | grep "inet " | awk '{print $2}' | cut -d/ -f1 | grep -v '^169\.254\.' | head -1)
    if [ -n "$IP" ]; then
        log "WiFi connected, IP: $IP"
        # Write the provision sentinel (both locations — /var/lib may be
        # volatile, /opt/doimus/data persists). doimus-provision checks it to
        # decide between normal boot and AP mode; a failed join must NOT
        # write it, or a bad password would permanently disable the setup AP.
        mkdir -p /var/lib/doimus-provision
        echo "$IP" > /var/lib/doimus-provision/provisioned
        echo "$IP" > /opt/doimus/data/provisioned
        exit 0
    fi
    sleep 2
done

log "no IP address obtained"
exit 1
