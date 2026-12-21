#!/bin/bash
# Wait (bounded) for NTP synchronization before the hub is started.
#
# The board has no RTC: on a fresh flash the clock starts at the Armbian base
# image's fake-hwclock timestamp (weeks/months stale) and NTP can only sync
# after the WiFi join has completed. Starting docker immediately raced that
# sync and the first `docker compose pull` failed TLS with "certificate is not
# yet valid". This gate forces the sync before the hub starts.
set -uo pipefail

LOG="/boot/doimus/docker.log"
STAMP="/run/systemd/timesync/synchronized"
WAIT_SECS="${DOIMUS_TIMESYNC_WAIT:-60}"

log() {
  echo "$(date '+%Y-%m-%d %H:%M:%S'): wait-timesync: $*" >> "$LOG" 2>/dev/null || true
}

# Ensure systemd-timesyncd is permitted and running (Debian's default NTP client).
timedatectl set-ntp true 2>/dev/null || true
systemctl start systemd-timesyncd.service 2>/dev/null || true

if [ -e "$STAMP" ]; then
  log "clock already synchronized ($(date -u '+%Y-%m-%d %H:%M:%SZ'))"
  exit 0
fi

log "waiting up to ${WAIT_SECS}s for NTP sync (clock now: $(date -u '+%Y-%m-%d %H:%M:%SZ'))"
deadline=$(( $(date +%s) + WAIT_SECS ))
while [ ! -e "$STAMP" ]; do
  if [ "$(date +%s)" -ge "$deadline" ]; then
    log "WARNING: clock not synchronized after ${WAIT_SECS}s (clock: $(date -u '+%Y-%m-%d %H:%M:%SZ')); continuing"
    exit 0
  fi
  sleep 1
done

log "clock synchronized ($(date -u '+%Y-%m-%d %H:%M:%SZ'))"
exit 0
