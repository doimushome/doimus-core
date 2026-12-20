#!/bin/bash
# Runs the built hub image the way a board does and asserts it actually works.
#
# The Dockerfile is otherwise only ever *built*: CI's `container` job pushes
# `:latest` with no runtime check, and a flashed board pulls that tag. This
# catches an image that builds cleanly but cannot serve — a missing runtime
# dependency, a bad uid, an unwritable data dir.
#
# Usage: scripts/smoke-image.sh [image]   (default: doimus-core:local)
set -uo pipefail

IMG="${1:-${IMG:-doimus-core:local}}"
NAME="${NAME:-doimus-smoke}"
PORT="${PORT:-18765}"
TIMEOUT="${TIMEOUT:-30}"

pass=0; fail=0
ok()   { echo "  PASS  $1"; pass=$((pass+1)); }
bad()  { echo "  FAIL  $1"; fail=$((fail+1)); }
check(){ [ "$2" = "$3" ] && ok "$1 ($2)" || bad "$1 — got [$2] want [$3]"; }

cleanup(){ docker rm -f "$NAME" >/dev/null 2>&1 || true; }
trap cleanup EXIT
cleanup

docker image inspect "$IMG" >/dev/null 2>&1 || { echo "FATAL: no such image: $IMG (run 'make build')"; exit 1; }

echo "==> $IMG"
# The prod image runs the hub as `doimus` (uid 1000) via its entrypoint, which
# keeps only CAP_SETUID/CAP_SETGID so plugin processes can run as
# `doimus-plugins`. A baked USER line would defeat that, so check the entrypoint.
case "$(docker inspect -f '{{.Config.Entrypoint}}' "$IMG")" in
  *doimus-entrypoint*) ok "entrypoint drops to doimus with plugin caps" ;;
  *) bad "unexpected entrypoint: $(docker inspect -f '{{.Config.Entrypoint}}' "$IMG")" ;;
esac
case "$(docker inspect -f '{{.Config.Healthcheck.Test}}' "$IMG")" in
  *health*) ok "HEALTHCHECK declared" ;;
  *) bad "HEALTHCHECK not declared" ;;
esac

echo "==> start (production env, own data dir — no bind mount)"
docker run -d --name "$NAME" -p "$PORT:8765" \
  -e DOIMUS_ENV=production \
  -e DOIMUS_DATA=/home/doimus/.doimus \
  -e DOIMUS_LOG_LEVEL=info \
  "$IMG" >/dev/null || { bad "container failed to start"; docker logs "$NAME" 2>&1 | tail -20; exit 1; }

for _ in $(seq 1 "$TIMEOUT"); do
  curl -fsS "http://localhost:$PORT/api/v1/system/health" >/dev/null 2>&1 && break
  sleep 1
done
HEALTH=$(curl -sS "http://localhost:$PORT/api/v1/system/health" 2>/dev/null)
case "$HEALTH" in
  *'"status":"ok"'*) ok "serves /system/health" ;;
  *) bad "serves /system/health — got [${HEALTH:-no response}]" ;;
esac

echo "==> runtime"
# exec runs as container uid 0 (no baked USER), so read the hub process's own
# uid from /proc/1/status rather than asking the exec shell who it is.
check "hub process uid" "$(docker exec "$NAME" sh -c 'awk "/^Uid:/{print \$2}" /proc/1/status' 2>/dev/null)" "1000"
check "hub keeps only setuid/setgid" "$(docker exec "$NAME" sh -c 'grep -E "^CapEff:" /proc/1/status | cut -f2' 2>/dev/null)" "00000000000000c0"
PLUGIN_GID=$(docker exec "$NAME" sh -c 'getent group doimus-plugins | cut -d: -f3' 2>/dev/null)
check "plugin user cannot read hub config" \
  "$(docker exec "$NAME" sh -c "setpriv --reuid=doimus-plugins --regid=${PLUGIN_GID:-1001} --clear-groups cat /home/doimus/.doimus/config.yaml >/dev/null 2>&1; echo \$?" 2>/dev/null)" "1"
case "$(docker logs "$NAME" 2>&1 | grep -c 'plugin filesystem isolation enabled')" in
  0) bad "plugin filesystem isolation not enabled" ;;
  *) ok "plugin filesystem isolation enabled" ;;
esac
NODE_V=$(docker exec "$NAME" node -v 2>/dev/null)
case "$NODE_V" in
  v2[2-9]*) ok "plugin sandbox runtime ($NODE_V)" ;;
  *) bad "plugin sandbox runtime missing — got [${NODE_V:-none}]" ;;
esac
case "$(docker exec "$NAME" git --version 2>/dev/null)" in
  git*) ok "git present (plugin install/update)" ;;
  *) bad "git missing — plugin clone would fail" ;;
esac
check "ffmpeg absent (plugins ship their own via @ffmpeg-installer)" "$(docker exec "$NAME" sh -c 'command -v ffmpeg || echo none' 2>/dev/null)" "none"
# Set by CI to the version it computed, so a build whose ldflags silently
# dropped the version fails here instead of publishing a :latest that reports
# 0.0.0-dev.
if [ -n "${EXPECT_VERSION:-}" ]; then
  GOT_VERSION=$(docker logs "$NAME" 2>&1 \
    | sed -n 's/.*"msg":"Doimus starting","version":"\([^"]*\)".*/\1/p' | head -1)
  check "injected version" "$GOT_VERSION" "$EXPECT_VERSION"
fi

echo "==> data dir"
check "config.yaml mode" "$(docker exec "$NAME" stat -c '%a' /home/doimus/.doimus/config.yaml 2>/dev/null)" "600"
check "pairing-pin.txt mode" "$(docker exec "$NAME" stat -c '%a' /home/doimus/.doimus/pairing-pin.txt 2>/dev/null)" "600"
echo "  INFO  $(docker exec "$NAME" ls /home/doimus/.doimus 2>/dev/null | tr '\n' ' ')"

echo "==> pairing"
PIN=$(docker exec "$NAME" cat /home/doimus/.doimus/pairing-pin.txt 2>/dev/null | tr -d '\r\n')
[ -n "$PIN" ] && ok "PIN issued" || bad "no PIN issued"
RESP=$(curl -sS -X POST "http://localhost:$PORT/api/v1/system/pair" \
  -H 'Content-Type: application/json' -d "{\"pin\":\"$PIN\"}" 2>/dev/null)
TOKEN=$(printf '%s' "$RESP" | sed -n 's/.*"token":"\([^"]*\)".*/\1/p')
[ -n "$TOKEN" ] && ok "correct PIN returns a token" || bad "correct PIN rejected: ${RESP:-no response}"

echo "==> auth"
check "authed /devices" "$(curl -sS -o /dev/null -w '%{http_code}' "http://localhost:$PORT/api/v1/devices" -H "Authorization: Bearer $TOKEN" 2>/dev/null)" "200"
check "unauthed /devices rejected" "$(curl -sS -o /dev/null -w '%{http_code}' "http://localhost:$PORT/api/v1/devices" 2>/dev/null)" "401"
check "wrong PIN rejected" "$(curl -sS -o /dev/null -w '%{http_code}' -X POST "http://localhost:$PORT/api/v1/system/pair" -H 'Content-Type: application/json' -d '{"pin":"000000"}' 2>/dev/null)" "401"

echo "==> docker HEALTHCHECK"
for _ in $(seq 1 20); do
  HS=$(docker inspect -f '{{.State.Health.Status}}' "$NAME" 2>/dev/null)
  [ "$HS" = healthy ] && break
  sleep 2
done
case "$HS" in healthy) ok "reaches healthy" ;; *) bad "health status [$HS]" ;; esac

echo
if [ "$fail" -eq 0 ]; then
  echo "==> $pass passed"
else
  echo "==> $pass passed, $fail FAILED"
  echo "--- container log ---"
  docker logs "$NAME" 2>&1 | tail -30
fi
[ "$fail" -eq 0 ]
