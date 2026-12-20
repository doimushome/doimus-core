#!/bin/sh
# Runs the hub as the unprivileged `doimus` user while keeping CAP_SETUID and
# CAP_SETGID as ambient capabilities, so it can place each plugin process under
# the separate `doimus-plugins` uid. The hub itself stays non-root; plugins
# cannot read config.yaml / doimus.db / pairing-pin.txt (0600, owned by doimus).
set -eu

DATA_DIR="${DOIMUS_DATA:-/home/doimus/.doimus}"
export DOIMUS_DATA="$DATA_DIR"
export HOME=/home/doimus

if [ "$(id -u)" = "0" ]; then
  mkdir -p "$DATA_DIR/plugin-data" 2>/dev/null || true
  chown doimus:doimus "$DATA_DIR" "$DATA_DIR/plugin-data" 2>/dev/null || true
  exec setpriv --reuid=doimus --regid=doimus --init-groups \
    --inh-caps=+setuid,+setgid --ambient-caps=+setuid,+setgid \
    /usr/local/bin/doimus "$@"
fi

exec /usr/local/bin/doimus "$@"
