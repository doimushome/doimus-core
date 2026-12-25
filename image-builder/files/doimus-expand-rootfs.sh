#!/bin/bash
# First-boot root filesystem auto-expand: the image ships a ~4 GB root partition
# (small download); on a freshly flashed card the rest stays unpartitioned. This
# moves the small DOIMUS config partition to the end of the card, grows root up
# to it (rewrite table + one reboot so the kernel re-reads it), then runs
# resize2fs online on the next boot. The layout is detected from the running
# disk, so it covers both boards (OPi: p1 root + p2 config; RPi: p1 boot +
# p2 root + p3 config).
set -uo pipefail

MARKER="/var/lib/doimus-provision/rootfs-expanded"
LOG="/boot/doimus/boot-debug.log"
MIN_FREE_SECTORS=$(( 1048576 )) # 512 MiB: a card with less tail is left as-is
ALIGN_SECTORS=$(( 2048 ))       # 1 MiB alignment for the moved config partition

log() {
  local msg
  msg="$(date '+%Y-%m-%d %H:%M:%S') [expand-rootfs] $*"
  echo "$msg"
  mountpoint -q /boot/doimus 2>/dev/null && echo "$msg" >> "$LOG" 2>/dev/null || true
}

finish() { # log a reason and mark the job done (never retry)
  log "$1"
  touch "$MARKER"
  exit 0
}

[ -f "$MARKER" ] && exit 0

ROOT_DEV=$(findmnt -n -o SOURCE / 2>/dev/null | sed 's/\[.*\]$//')
case "$ROOT_DEV" in
  /dev/mmcblk[0-9]*p[0-9]*) ;;
  *) finish "root is ${ROOT_DEV:-unknown}, not an SD partition - nothing to expand" ;;
esac

DISK="${ROOT_DEV%p*}"
ROOT_PART="${ROOT_DEV##*p}"

CFG_DEV=$(findmnt -n -o SOURCE /boot/doimus 2>/dev/null || blkid -L DOIMUS 2>/dev/null || true)
case "$CFG_DEV" in
  "${DISK}"p[0-9]*) ;;
  *) finish "config partition (LABEL=DOIMUS) not found on ${DISK} - skipping" ;;
esac
CFG_PART="${CFG_DEV##*p}"

TOTAL=$(blockdev --getsz "$DISK" 2>/dev/null || echo 0)
DUMP=$(sfdisk --dump "$DISK" 2>/dev/null || true)
if [ "$TOTAL" -le 0 ] || [ -z "$DUMP" ]; then log "cannot read partition table on ${DISK}"; exit 1; fi

part_field() {
  local idx="$1" field="$2" line
  line=$(printf '%s\n' "$DUMP" | grep -E "^${DISK}p${idx}[[:space:]]*:")
  printf '%s\n' "$line" | sed -E "s/.*${field}=[[:space:]]*([0-9]+).*/\1/"
}

ROOT_START=$(part_field "$ROOT_PART" start)
ROOT_SIZE=$(part_field "$ROOT_PART" size)
CFG_START=$(part_field "$CFG_PART" start)
CFG_SIZE=$(part_field "$CFG_PART" size)
if [ -z "$ROOT_START" ] || [ -z "$ROOT_SIZE" ] || [ -z "$CFG_START" ] || [ -z "$CFG_SIZE" ]; then
  log "cannot parse partition table"; exit 1
fi

PARTS=$(printf '%s\n' "$DUMP" | sed -n "s|^${DISK}p\\([0-9][0-9]*\\)[[:space:]]*:.*|\\1|p")
LAST_END=0
for i in $PARTS; do
  s=$(part_field "$i" start); z=$(part_field "$i" size)
  [ -n "$s" ] && [ -n "$z" ] || continue
  e=$(( s + z ))
  [ "$e" -gt "$LAST_END" ] && LAST_END=$e
done
FREE=$(( TOTAL - LAST_END ))

if [ "$FREE" -lt "$MIN_FREE_SECTORS" ]; then
  # already expanded (boot after the table rewrite) or no meaningful tail
  if resize2fs "$ROOT_DEV" >/dev/null 2>&1; then
    finish "root filesystem is at its full partition size (free tail $(( FREE / 2048 )) MiB); nothing more to do"
  fi
  log "resize2fs failed on ${ROOT_DEV}"; exit 1
fi

# The config partition must be last and nothing else may lie after root, or
# growing root to the new config position would overwrite a partition.
for i in $PARTS; do
  [ "$i" = "$ROOT_PART" ] && continue
  s=$(part_field "$i" start)
  if [ "$i" = "$CFG_PART" ]; then
    [ "$(( s + CFG_SIZE ))" = "$LAST_END" ] || finish "config partition is not the last partition on ${DISK} - refusing to rewrite the table"
  elif [ "$s" -gt "$ROOT_START" ]; then
    finish "partition ${i} lies after the root partition - refusing to rewrite the table"
  fi
done

NEW_CFG_START=$(( ((TOTAL - CFG_SIZE) / ALIGN_SECTORS) * ALIGN_SECTORS ))
NEW_ROOT_SIZE=$(( NEW_CFG_START - ROOT_START ))

log "expanding root: ${ROOT_SIZE} -> ${NEW_ROOT_SIZE} sectors (${FREE} sectors free after the image)"
printf '%s\n' "$DUMP" > /var/lib/doimus-provision/partition-table.before 2>/dev/null || true

# Unmount the config partition, copy it to the end of the card (an area no
# partition uses, so a failed rewrite loses nothing), then rewrite the table.
# --no-reread: the mounted root blocks an immediate re-read; the next boot
# reads the new table from disk.
sync
umount /boot/doimus 2>/dev/null || true
if mountpoint -q /boot/doimus 2>/dev/null; then
  log "could not unmount ${CFG_DEV} - aborting expansion"; exit 1
fi

if ! dd if="$CFG_DEV" of="$DISK" bs=512 seek="$NEW_CFG_START" count="$CFG_SIZE" conv=notrunc status=none; then
  log "could not copy ${CFG_DEV} to the end of ${DISK}"; exit 1
fi
sync

NEW_DUMP=$(printf '%s\n' "$DUMP" | awk \
  -v id="$DISK" -v r="$ROOT_PART" -v c="$CFG_PART" \
  -v rsize="$NEW_ROOT_SIZE" -v cstart="$NEW_CFG_START" '
  $1 == id "p" r { sub(/size=[[:space:]]*[0-9]+/, "size= " rsize) }
  $1 == id "p" c { sub(/start=[[:space:]]*[0-9]+/, "start= " cstart) }
  { print }')
if ! printf '%s\n' "$NEW_DUMP" | sfdisk --no-reread --force "$DISK" >/dev/null 2>&1; then
  log "sfdisk rewrite failed on ${DISK}"; mount /boot/doimus 2>/dev/null || true; exit 1
fi
sync
log "partition table rewritten; rebooting so the kernel sees the new layout"
# --no-block: a blocking reboot request would wait on this unit finishing.
systemctl --no-block reboot
exit 0
