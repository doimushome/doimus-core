#!/bin/bash
# Applies a Doimus hub update requested from the app.
#
# The hub writes /opt/doimus/data/update-requested (the target version) when
# the user taps Install in the app. A host-side systemd path unit + timer
# (doimus-update.path / doimus-update.timer, installed by the Doimus image and
# the Linux installer) run this script. It pulls the target image, recreates
# the compose stack, waits for the hub to become healthy, and rolls back to the
# previous image if the new one never comes up. With no request it exits at
# once, so the timer costs nothing.
set -uo pipefail

DATA_DIR="${DOIMUS_DATA_DIR:-/opt/doimus/data}"
COMPOSE_FILE="${DOIMUS_COMPOSE_FILE:-/opt/doimus/docker-compose.yml}"
REQUEST="$DATA_DIR/update-requested"
STATUS="$DATA_DIR/update-status.json"
IMAGE_REPO="ghcr.io/doimushome/doimus-core"
HEALTH_TIMEOUT="${DOIMUS_UPDATE_HEALTH_TIMEOUT:-240}"

json_escape() {
  printf '%s' "$1" | tr '\n\r\t' '   ' | sed 's/\\/\\\\/g; s/"/\\"/g'
}

# state: pulling | restarting | done | failed. Written atomically and readable
# by the hub container (uid 1000) which serves it in /system/update/check.
write_status() {
  local state="$1" version="$2" message="$3"
  printf '{"state":"%s","version":"%s","message":"%s","updated_at":"%s"}\n' \
    "$state" "$version" "$(json_escape "$message")" "$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
    > "$STATUS.tmp" 2>/dev/null || true
  mv -f "$STATUS.tmp" "$STATUS" 2>/dev/null || true
  chmod 644 "$STATUS" 2>/dev/null || true
}

[ -f "$REQUEST" ] || exit 0

target=$(tr -d '[:space:]' < "$REQUEST" 2>/dev/null || true)
# The request carries a GitHub release version; accept only plain semver so a
# malformed flag can never become part of an image reference or a command.
if ! printf '%s' "$target" | grep -Eq '^[0-9]+\.[0-9]+\.[0-9]+$'; then
  rm -f "$REQUEST"
  write_status failed "" "invalid update version requested"
  exit 1
fi
# Consume the request before anything slow: a failed pull must not replay on
# every timer tick, and a second trigger must not start a parallel update.
rm -f "$REQUEST"

DOCKER="$(command -v docker 2>/dev/null || echo /usr/bin/docker)"
compose() { "$DOCKER" compose -f "$COMPOSE_FILE" "$@"; }

# Drop hub images no container uses. The running hub image stays (it is in use
# by the container), so this is safe before the pull and clears the image the
# update just replaced afterwards. Without it every upgrade leaves the previous
# ~650 MB image behind and small SD cards fill up.
prune_unused_images() {
  "$DOCKER" image prune -a -f >/dev/null 2>&1 || true
}

rollback() {
  # $1 target version, $2 previous image id (may be empty), $3 message
  if [ -n "$2" ]; then
    "$DOCKER" tag "$2" "$IMAGE_REPO:latest" >/dev/null 2>&1 || true
    compose up -d >/dev/null 2>&1 || true
  fi
  write_status failed "$1" "$3"
}

write_status pulling "$target" "Pulling the new hub image"
prune_unused_images

if ! "$DOCKER" pull "$IMAGE_REPO:$target"; then
  write_status failed "$target" "Could not pull the update image $IMAGE_REPO:$target"
  exit 1
fi

# Remember the image the hub is running now so a failed update can roll back.
old_image=""
cid=$(compose ps -q doimus 2>/dev/null | head -1)
if [ -n "$cid" ]; then
  old_image=$("$DOCKER" inspect -f '{{.Image}}' "$cid" 2>/dev/null || true)
fi
if [ -z "$old_image" ]; then
  old_image=$("$DOCKER" image inspect -f '{{.Id}}' "$IMAGE_REPO:latest" 2>/dev/null || true)
fi

# The compose file runs :latest; point it at the exact version just pulled.
if ! "$DOCKER" tag "$IMAGE_REPO:$target" "$IMAGE_REPO:latest"; then
  write_status failed "$target" "Could not tag the new hub image"
  exit 1
fi

write_status restarting "$target" "Restarting the hub on version $target"
if ! compose up -d; then
  rollback "$target" "$old_image" "Could not start the new hub container — rolled back"
  exit 1
fi

# Wait for the new container's healthcheck to pass. The hub only starts its
# HTTP listener after its plugins have loaded, so this can take a minute.
healthy=0
deadline=$(( $(date +%s) + HEALTH_TIMEOUT ))
while [ "$(date +%s)" -lt "$deadline" ]; do
  cid=$(compose ps -q doimus 2>/dev/null | head -1)
  if [ -n "$cid" ]; then
    state=$("$DOCKER" inspect -f '{{if .State.Health}}{{.State.Health.Status}}{{else}}{{.State.Status}}{{end}}' "$cid" 2>/dev/null || true)
    if [ "$state" = "healthy" ]; then
      healthy=1
      break
    fi
    # A container that exited or is already unhealthy is not coming back.
    if [ "$state" = "exited" ] || [ "$state" = "dead" ] || [ "$state" = "unhealthy" ]; then
      break
    fi
  fi
  sleep 3
done

if [ "$healthy" != 1 ]; then
  rollback "$target" "$old_image" "Version $target did not become healthy — rolled back"
  exit 1
fi

# The previous image is now unused by any container — reclaim its space.
prune_unused_images
write_status done "$target" "Updated to version $target"
exit 0
