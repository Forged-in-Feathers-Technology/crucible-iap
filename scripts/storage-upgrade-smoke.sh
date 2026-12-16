#!/usr/bin/env bash
# Upgrade a published v0.9.11 Compose install with MinIO data, then migrate it.
set -Eeuo pipefail

usage() {
  echo "usage: $0 API@sha256:… UI@sha256:…" >&2
  exit 2
}
if [[ ${STORAGE_UPGRADE_LOCAL_IMAGES:-false} == true ]]; then
  [[ $# == 0 ]] || usage
  new_api=${STORAGE_UPGRADE_API_IMAGE:?set STORAGE_UPGRADE_API_IMAGE}
  new_ui=${STORAGE_UPGRADE_UI_IMAGE:?set STORAGE_UPGRADE_UI_IMAGE}
  docker image inspect "$new_api" "$new_ui" >/dev/null
else
  [[ $# == 2 ]] || usage
  new_api=$1
  new_ui=$2
  for ref in "$new_api" "$new_ui"; do
    [[ $ref =~ ^ghcr\.io/forged-in-feathers-technology/crucible-iap-(api|ui)@sha256:[0-9a-f]{64}$ ]] || usage
  done
fi

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
tmp=$(mktemp -d "${TMPDIR:-/tmp}/crucible-storage-upgrade.XXXXXX")
project="storage-upgrade-$(printf '%s' "$$-$RANDOM" | sha256sum | cut -c1-10)"
runner_network=crucible-runner
network_created=false

cleanup() {
  rc=$?
  trap - EXIT
  if (( rc != 0 )); then
    if [[ -f $tmp/current-compose.yml ]]; then
      (cd "$tmp" && COMPOSE_PROJECT_NAME="$project" COMPOSE_FILE="$tmp/current-base.yml:$tmp/current-compose.yml" \
        docker compose --profile storage-migration logs --tail=80) >&2 || true
    elif [[ -f $tmp/old-compose.yml ]]; then
      (cd "$tmp" && COMPOSE_PROJECT_NAME="$project" \
        docker compose -f "$tmp/old-compose.yml" -f "$tmp/old-override.yml" logs --tail=80) >&2 || true
    fi
  fi
  if [[ -f $tmp/current-compose.yml ]]; then
    (cd "$tmp" && COMPOSE_PROJECT_NAME="$project" COMPOSE_FILE="$tmp/current-base.yml:$tmp/current-compose.yml" \
      docker compose --profile storage-migration down --volumes --remove-orphans) >/dev/null 2>&1 || true
  fi
  if [[ -f $tmp/old-compose.yml ]]; then
    (cd "$tmp" && COMPOSE_PROJECT_NAME="$project" \
      docker compose -f "$tmp/old-compose.yml" -f "$tmp/old-override.yml" down --volumes --remove-orphans) >/dev/null 2>&1 || true
  fi
  if $network_created; then docker network rm "$runner_network" >/dev/null 2>&1 || true; fi
  rm -rf -- "$tmp"
  exit "$rc"
}
trap cleanup EXIT

if docker network inspect "$runner_network" >/dev/null 2>&1; then
  echo "refusing existing Docker network: $runner_network" >&2
  exit 1
fi
docker network create "$runner_network" >/dev/null
network_created=true

git -C "$root" show v0.9.11:docker-compose.yml > "$tmp/old-compose.yml"
cp "$root/docker-compose.yml" "$tmp/current-base.yml"
git -C "$root" show v0.9.11:.env.example > "$tmp/.env"
mkdir -p "$tmp/deploy"
cp -a "$root/deploy/caddy" "$root/deploy/prometheus" "$root/deploy/grafana" "$tmp/deploy/"
cat >> "$tmp/.env" <<'EOF'
CRUCIBLE_BASE_URL=http://localhost
CRUCIBLE_SECRET_KEY=storage-upgrade-smoke-secret-at-least-32-chars
POSTGRES_DB=crucible_upgrade_smoke
POSTGRES_USER=crucible_upgrade_smoke
POSTGRES_PASSWORD=storage-upgrade-smoke-db-password
MINIO_ACCESS_KEY=minioadmin
MINIO_SECRET_KEY=storage-upgrade-smoke-object-password
LOCAL_AUTH_ENABLED=true
LOCAL_AUTH_EMAIL=upgrade-smoke@example.invalid
LOCAL_AUTH_PASSWORD=storage-upgrade-smoke-admin-password
OIDC_ISSUER_URL=
OIDC_CLIENT_ID=
OIDC_CLIENT_SECRET=
OIDC_REDIRECT_URL=
CADDY_ACME_EMAIL=
CRUCIBLE_API_EXPOSE=127.0.0.1
EOF
free_port() {
  python3 - <<'PY'
import socket
s = socket.socket()
s.bind(("127.0.0.1", 0))
print(s.getsockname()[1])
s.close()
PY
}
api_port=$(free_port)
ui_port=$(free_port)
cat >> "$tmp/.env" <<EOF
CRUCIBLE_API_PORT=$api_port
CRUCIBLE_UI_EXPOSE=127.0.0.1
CRUCIBLE_UI_PORT=$ui_port
EOF
cat > "$tmp/old-override.yml" <<'YAML'
services:
  crucible-api:
    build: !reset null
    image: ghcr.io/ponack/crucible-iap-api:0.9.11
  crucible-worker:
    build: !reset null
    image: ghcr.io/ponack/crucible-iap-api:0.9.11
  crucible-ui:
    build: !reset null
    image: ghcr.io/ponack/crucible-iap-ui:0.9.11
YAML

docker pull ghcr.io/ponack/crucible-iap-api:0.9.11
docker pull ghcr.io/ponack/crucible-iap-ui:0.9.11
(cd "$tmp" && COMPOSE_PROJECT_NAME="$project" \
  docker compose -f "$tmp/old-compose.yml" -f "$tmp/old-override.yml" \
  up -d --wait minio crucible-api crucible-worker crucible-ui)

old_minio=$(cd "$tmp" && COMPOSE_PROJECT_NAME="$project" \
  docker compose -f "$tmp/old-compose.yml" -f "$tmp/old-override.yml" ps -q minio)
[[ -n $old_minio ]] || { echo "v0.9.11 MinIO container did not start" >&2; exit 1; }
docker exec "$old_minio" sh -lc '
  set -e
  mc alias set legacy http://localhost:9000 minioadmin storage-upgrade-smoke-object-password >/dev/null
  mc mb --ignore-existing legacy/crucible-state
  mc mb --ignore-existing legacy/crucible-artifacts
  printf "%s" '\''{"version":4,"terraform_version":"1.9.0","serial":17,"lineage":"v0.9.11-upgrade-smoke","outputs":{},"resources":[]} '\'' | mc pipe legacy/crucible-state/upgrade-smoke/current.json
  printf "legacy run log\\n" | mc pipe legacy/crucible-artifacts/runs/upgrade-smoke.log
'

verify_state() {
  local container=$1 alias=$2
  docker exec "$container" sh -lc "mc cat $alias/crucible-state/upgrade-smoke/current.json" | \
    grep -Fq '"serial":17'
  docker exec "$container" sh -lc "mc cat $alias/crucible-artifacts/runs/upgrade-smoke.log" | \
    grep -Fq 'legacy run log'
}
verify_state "$old_minio" legacy
curl -fsS --max-time 15 "http://127.0.0.1:$api_port/health" >/dev/null
curl -fsS --max-time 15 "http://127.0.0.1:$ui_port/login" >/dev/null

cat > "$tmp/current-compose.yml" <<YAML
services:
  crucible-api:
    image: $new_api
    build: !reset null
  crucible-worker:
    image: $new_api
    build: !reset null
  crucible-ui:
    image: $new_ui
    build: !reset null
YAML
COMPOSE_PROJECT_NAME="$project" COMPOSE_FILE="$tmp/current-base.yml:$tmp/current-compose.yml" \
  docker compose config --quiet

# Upgrade the same Compose project and named MinIO volume, with no object-store selectors.
(cd "$tmp" && COMPOSE_PROJECT_NAME="$project" \
  COMPOSE_FILE="$tmp/current-base.yml:$tmp/current-compose.yml" \
  docker compose up -d --wait crucible-api crucible-worker crucible-ui)
new_minio=$(cd "$tmp" && COMPOSE_PROJECT_NAME="$project" \
  COMPOSE_FILE="$tmp/current-base.yml:$tmp/current-compose.yml" \
  docker compose ps -q minio)
docker exec "$new_minio" sh -lc \
  'mc alias set legacy http://localhost:9000 minioadmin storage-upgrade-smoke-object-password >/dev/null'
verify_state "$new_minio" legacy
curl -fsS --max-time 15 "http://127.0.0.1:$api_port/health" >/dev/null
curl -fsS --max-time 15 "http://127.0.0.1:$ui_port/login" >/dev/null

# Keep the old named volume mounted only by its source service during migration.
cat >> "$tmp/.env" <<'EOF'
OBJECT_STORAGE_IMAGE=rustfs/rustfs@sha256:69bd3c4d8d79b74723bfd68c9fbd9085155d4d4b44a5a136d87502f3075cc68c
OBJECT_STORAGE_DATA_VOLUME=rustfs_data
OBJECT_STORAGE_HEALTHCHECK=curl -fsS http://127.0.0.1:9000/health/ready
EOF
(cd "$tmp" && COMPOSE_PROJECT_NAME="$project" \
  COMPOSE_FILE="$tmp/current-base.yml:$tmp/current-compose.yml" \
  docker compose stop crucible-api crucible-worker minio)
(cd "$tmp" && COMPOSE_PROJECT_NAME="$project" \
  COMPOSE_FILE="$tmp/current-base.yml:$tmp/current-compose.yml" \
  docker compose --profile storage-migration \
  up -d --wait minio minio-migration-source)

source_container=$(cd "$tmp" && COMPOSE_PROJECT_NAME="$project" \
  COMPOSE_FILE="$tmp/current-base.yml:$tmp/current-compose.yml" \
  docker compose ps -q minio-migration-source)
[[ -n $source_container ]] || { echo "legacy MinIO source did not start" >&2; exit 1; }
docker exec "$source_container" sh -lc \
  'mc alias set legacy http://localhost:9000 minioadmin storage-upgrade-smoke-object-password >/dev/null && mc alias set target http://minio:9000 minioadmin storage-upgrade-smoke-object-password >/dev/null'

(cd "$tmp" && COMPOSE_PROJECT_NAME="$project" \
  COMPOSE_FILE="$tmp/current-base.yml:$tmp/current-compose.yml" \
  "$root/scripts/storage-migrate.sh")
(cd "$tmp" && COMPOSE_PROJECT_NAME="$project" \
  COMPOSE_FILE="$tmp/current-base.yml:$tmp/current-compose.yml" \
  "$root/scripts/storage-migrate.sh" --apply)
verify_state "$source_container" target

(cd "$tmp" && COMPOSE_PROJECT_NAME="$project" \
  COMPOSE_FILE="$tmp/current-base.yml:$tmp/current-compose.yml" \
  docker compose --profile storage-migration stop minio-migration-source)
(cd "$tmp" && COMPOSE_PROJECT_NAME="$project" \
  COMPOSE_FILE="$tmp/current-base.yml:$tmp/current-compose.yml" \
  docker compose up -d --wait crucible-api crucible-worker crucible-ui)
curl -fsS --max-time 15 "http://127.0.0.1:$api_port/health" >/dev/null
curl -fsS --max-time 15 "http://127.0.0.1:$ui_port/login" >/dev/null

echo "storage upgrade smoke passed: v0.9.11 MinIO state survived image upgrade and RustFS migration"
