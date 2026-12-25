#!/usr/bin/env bash
# Prune stale ghcr.io package versions.
#
# One container push publishes an OCI index plus one manifest per platform
# (amd64, arm64) plus an attestation manifest per platform — 5 versions — and
# every push to main leaves a new dev/sha tag behind that is never reused.
# Nothing pulls the old ones: boards bake the image at build time and
# docker-compose.prod.yml pins `latest`. Keep `latest`, the newest
# KEEP_RELEASES release tags and the newest KEEP_DEV dev builds, along with
# every manifest those reference (an index's platform/attestation manifests
# are untagged versions themselves — deleting one would break the tag). Delete
# the rest once it is MIN_AGE_HOURS old, so a concurrent push is never torn down.
#
# Usage: scripts/prune-images.sh
# Env: GH_TOKEN (gh auth if unset), OWNER=doimushome, PACKAGE=doimus-core,
#      KEEP_RELEASES=10, KEEP_DEV=5, MIN_AGE_HOURS=24, DRY_RUN=0
set -euo pipefail

OWNER="${OWNER:-doimushome}"
PACKAGE="${PACKAGE:-doimus-core}"
KEEP_RELEASES="${KEEP_RELEASES:-10}"
KEEP_DEV="${KEEP_DEV:-5}"
MIN_AGE_HOURS="${MIN_AGE_HOURS:-24}"
DRY_RUN="${DRY_RUN:-0}"

api="orgs/${OWNER}/packages/container/${PACKAGE}/versions"
registry="ghcr.io/${OWNER}/${PACKAGE}"
registry="$(printf '%s' "$registry" | tr '[:upper:]' '[:lower:]')"

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

# gh api --paginate concatenates pages; page manually so jq gets JSONL.
page=1
: > "$tmp/versions.jsonl"
while :; do
  out="$(gh api "${api}?per_page=100&page=${page}")"
  jq -c '.[]' <<< "$out" >> "$tmp/versions.jsonl"
  [ "$(jq 'length' <<< "$out")" -lt 100 ] && break
  page=$((page + 1))
done

# Versions to keep: `latest`, the newest release tags (X.Y.Z), the newest dev
# builds (every other tag: sha-<full>, X.Y.Z-dev-<short>). One version carries
# several tags, so dedupe by id.
jq -rs --argjson keep_releases "$KEEP_RELEASES" --argjson keep_dev "$KEEP_DEV" '
  def tags: (.metadata.container.tags // []);
  def is_release: tags | any(test("^[0-9]+\\.[0-9]+\\.[0-9]+$"));
  def release_key: tags | map(select(test("^[0-9]+\\.[0-9]+\\.[0-9]+$"))) | first;
  .
  | (
      map(select(tags | index("latest")))
      + (map(select(is_release))
         | sort_by(release_key | split(".") | map(tonumber))
         | reverse | .[:$keep_releases])
      + (map(select((tags | length) > 0 and (is_release | not)))
         | sort_by(.created_at) | reverse | .[:$keep_dev])
    )
  | unique_by(.id)
  | .[]
  | [.id, .name, (tags | join(",")), .created_at] | @tsv
' "$tmp/versions.jsonl" > "$tmp/kept.tsv"

# Protect each kept version's digest and every manifest its index references.
: > "$tmp/protected"
unresolved=0
while IFS=$'\t' read -r _id digest _tags _created; do
  [ -n "$digest" ] || continue
  printf '%s\n' "$digest" >> "$tmp/protected"
  if raw="$(docker buildx imagetools inspect "${registry}@${digest}" --raw 2>/dev/null)"; then
    jq -r '.manifests[]?.digest // empty' <<< "$raw" >> "$tmp/protected" || true
  else
    echo "warning: cannot resolve ${digest}; leaving untagged versions untouched" >&2
    unresolved=1
  fi
done < "$tmp/kept.tsv"

jq -rs --rawfile prot "$tmp/protected" --argjson min_age "$MIN_AGE_HOURS" --argjson unresolved "$unresolved" '
  ($prot | split("\n") | map(select(length > 0))) as $keepdigests
  | .[]
  | select(.name as $n | ($keepdigests | index($n)) | not)
  | select(($unresolved == 0) or ((.metadata.container.tags // []) | length) > 0)
  | select((.created_at | fromdateiso8601) < (now - ($min_age * 3600)))
  | [.id, .name, (((.metadata.container.tags // []) | join(",")) | if . == "" then "untagged" else . end), .created_at] | @tsv
' "$tmp/versions.jsonl" > "$tmp/delete.tsv"

total="$(wc -l < "$tmp/versions.jsonl" | tr -d ' ')"
kept="$(wc -l < "$tmp/kept.tsv" | tr -d ' ')"
deleted=0
failed=0

while IFS=$'\t' read -r id digest tags created; do
  [ -n "$id" ] || continue
  label="${tags:-untagged}"
  if [ "$DRY_RUN" = "1" ]; then
    echo "would delete ${id} ${label} ${created} ${digest}"
    continue
  fi
  if out="$(gh api -X DELETE "${api}/${id}" 2>&1)"; then
    echo "deleted ${id} ${label} ${created}"
    deleted=$((deleted + 1))
  else
    echo "could not delete ${id} ${label} ${created}: ${out}" >&2
    failed=$((failed + 1))
  fi
done < "$tmp/delete.tsv"

if [ "$DRY_RUN" = "1" ]; then
  echo "dry run: ${total} versions, ${kept} kept"
else
  echo "${total} versions, ${kept} kept, ${deleted} deleted, ${failed} failed"
fi
