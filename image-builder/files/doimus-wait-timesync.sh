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
WAIT_SECS=60

log() {
  echo "$(date '+%Y-%m-%d %H:%M:%S'): wait-timesync: $*" >> "$LOG" 2>/dev/null || true
}

# Enables and starts systemd-timesyncd if it is not already running.
timedatectl set-ntp true 2>/dev/null || true

[ -e "$STAMP" ] || log "waiting up to ${WAIT_SECS}s for NTP sync (clock now: $(date -u '+%Y-%m-%dT%H:%M:%SZ'))"
i=0
while [ ! -e "$STAMP" ] && [ "$i" -lt "$WAIT_SECS" ]; do
  sleep 1
  i=$((i + 1))
done

if [ -e "$STAMP" ]; then
  log "clock synchronized ($(date -u '+%Y-%m-%dT%H:%M:%SZ'))"
else
  log "WARNING: clock not synchronized after ${WAIT_SECS}s (clock: $(date -u '+%Y-%m-%dT%H:%M:%SZ')); continuing"
fi
exit 0
