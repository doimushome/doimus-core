#!/bin/bash
# Reconciles the board's sshd with the state the user asked for in the app.
# The hub writes /opt/doimus/data/ssh-desired when the user flips the SSH
# toggle in the app. This script starts or stops sshd to match and writes
# the outcome back to /opt/doimus/data/ssh-active, which is what the app shows.
#
# Invoked both at boot (via doimus-ssh-sync.service) and periodically (via
# doimus-ssh-sync.timer) so a toggle is honoured even when the path-based
# trigger (inotify) fails to fire across the container bind mount.
set -uo pipefail

DESIRED=/opt/doimus/data/ssh-desired
ACTIVE=/opt/doimus/data/ssh-active

# Ensure the data directory exists.
mkdir -p /opt/doimus/data 2>/dev/null || true

# Default SSH to ON on first boot so the user can always recover via SSH.
# After the app connects, its toggle overrides this. If the user explicitly
# set the toggle before ever connecting, honor that explicit choice instead.
if [ ! -f "$DESIRED" ]; then
  echo "on" > "$DESIRED" 2>/dev/null || true
fi

# Recovery escape hatch: if a file named "ssh-enable" exists on the FAT32 boot
# partition (accessible from any OS by mounting the SD card), force SSH on.
# This lets the user recover a board whose SSH toggle is broken without serial.
if [ -f /boot/doimus/ssh-enable ] || [ -f /boot/doimus/SSH-ENABLE ]; then
  echo "on" > "$DESIRED" 2>/dev/null || true
fi

if [ -f "$DESIRED" ]; then
  val=$(tr '[:upper:]' '[:lower:]' < "$DESIRED" | tr -d '[:space:]')
  if [ "$val" = "on" ]; then
    want="on"
  fi
fi

# Try the common service names: Debian/Armbian use ssh.service, others use sshd.service.
SSH_SVC=""
for svc in ssh.service sshd.service; do
  if systemctl list-unit-files "$svc" 2>/dev/null | grep -q "$svc"; then
    SSH_SVC="$svc"
    break
  fi
done

if [ -z "$SSH_SVC" ]; then
  echo "no ssh service found" >&2
  echo "$want" > "$ACTIVE" 2>/dev/null || true
  exit 0
fi

if [ "$want" = "on" ]; then
  systemctl start "$SSH_SVC" 2>/dev/null || systemctl restart "$SSH_SVC" 2>/dev/null || true
else
  systemctl stop "$SSH_SVC" 2>/dev/null || true
fi

echo "$want" > "$ACTIVE" 2>/dev/null || true
exit 0