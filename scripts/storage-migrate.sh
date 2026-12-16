#!/usr/bin/env bash
set -euo pipefail

apply_args=()
case "${1:-}" in
  "") ;;
  --apply) apply_args=(--apply) ;;
  *) echo "usage: scripts/storage-migrate.sh [--apply]" >&2; exit 2 ;;
esac
if [[ $# -gt 1 ]]; then
  echo "usage: scripts/storage-migrate.sh [--apply]" >&2
  exit 2
fi

compose_config=$(docker compose config)
if ! grep -q 'image: rustfs/rustfs' <<<"$compose_config" || ! grep -q 'rustfs_data' <<<"$compose_config"; then
  echo "RustFS target is not selected. Set OBJECT_STORAGE_IMAGE and OBJECT_STORAGE_DATA_VOLUME in .env first." >&2
  exit 1
fi

for service in crucible-api crucible-worker; do
  container=$(docker compose ps -q "$service")
  if [[ -n "$container" ]] && [[ "$(docker inspect --format '{{.State.Running}}' "$container")" == "true" ]]; then
    echo "Stop $service before migrating so the source bucket cannot change." >&2
    exit 1
  fi
done

require_healthy() {
  local service="$1"
  local container="$2"
  if [[ -z "$container" ]]; then
    echo "$service is not running. Start and wait for it to become healthy before migration." >&2
    exit 1
  fi
  local status
  status=$(docker inspect --format '{{if .State.Health}}{{.State.Health.Status}}{{else}}no-healthcheck{{end}}' "$container")
  if [[ "$status" != "healthy" ]]; then
    echo "$service health is $status; refusing migration." >&2
    exit 1
  fi
}

require_healthy minio "$(docker compose ps -q minio)"
require_healthy minio-migration-source "$(docker compose --profile storage-migration ps -q minio-migration-source)"

if [[ ${#apply_args[@]} -eq 0 ]]; then
  echo "Preview only. Pass --apply to copy and verify; no source data will be deleted."
else
  echo "Applying copy. Source objects and the minio_data volume will be preserved."
fi

docker compose --profile storage-migration run --rm --no-deps crucible-api storage-migrate "${apply_args[@]}"
