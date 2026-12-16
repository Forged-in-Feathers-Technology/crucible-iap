#!/usr/bin/env bash
# End-to-end proof for MinIO-to-RustFS storage migration.
set -euo pipefail

project=crucible-storage-migration-smoke
api_image=crucible-storage-migration-smoke-api:local
network_created=0
env_created=0
source_container=

cleanup() {
  COMPOSE_PROJECT_NAME="$project" docker compose --profile storage-migration down --volumes --remove-orphans >/dev/null 2>&1 || true
  docker image rm "$api_image" >/dev/null 2>&1 || true
  if [[ "$network_created" == 1 ]]; then docker network rm crucible-runner >/dev/null 2>&1 || true; fi
  rm -f /tmp/crucible-storage-migration-extra.log
  if [[ "$env_created" == 1 ]]; then rm -f .env; fi
}
if [[ -e .env ]]; then
  echo "Refusing to overwrite .env; run this proof from a clean checkout." >&2
  exit 1
fi
cat > .env <<'EOF'
CRUCIBLE_BASE_URL=http://localhost
CRUCIBLE_SECRET_KEY=storage-migration-smoke-secret
POSTGRES_PASSWORD=storage-migration-smoke-password
MINIO_ACCESS_KEY=minioadmin
MINIO_SECRET_KEY=storage-migration-smoke-password
OBJECT_STORAGE_IMAGE=rustfs/rustfs@sha256:69bd3c4d8d79b74723bfd68c9fbd9085155d4d4b44a5a136d87502f3075cc68c
OBJECT_STORAGE_DATA_VOLUME=rustfs_data
OBJECT_STORAGE_HEALTHCHECK=curl -fsS http://127.0.0.1:9000/health/ready
CRUCIBLE_API_IMAGE=crucible-storage-migration-smoke-api:local
AUTHENTIK_SECRET_KEY=storage-migration-smoke-authentik-secret
AUTHENTIK_BOOTSTRAP_EMAIL=smoke@example.test
AUTHENTIK_BOOTSTRAP_PASSWORD=storage-migration-smoke-authentik-password
EOF
env_created=1
trap cleanup EXIT

if ! docker network inspect crucible-runner >/dev/null 2>&1; then
  docker network create crucible-runner >/dev/null
  network_created=1
fi

export COMPOSE_PROJECT_NAME="$project"
docker build -f deploy/Dockerfile.api -t "$api_image" .
docker compose --profile storage-migration up -d --wait minio minio-migration-source
source_container=$(docker compose ps -q minio-migration-source)
target_container=$(docker compose ps -q minio)
test -n "$source_container" && test -n "$target_container"

docker exec "$source_container" sh -lc '
  set -e
  mc alias set src http://localhost:9000 minioadmin storage-migration-smoke-password >/dev/null
  mc mb --ignore-existing src/crucible-state
  mc mb --ignore-existing src/crucible-artifacts
  printf "%s" '\''{"version":4,"terraform_version":"1.9.0","serial":12,"lineage":"smoke","outputs":{},"resources":[]} '\'' | mc pipe src/crucible-state/smoke/current.json
  printf "run log fixture\\n" | mc pipe src/crucible-artifacts/runs/smoke.log
  dd if=/dev/zero bs=1M count=20 2>/dev/null | mc pipe src/crucible-artifacts/plans/multipart.bin
  mc alias set target http://minio:9000 minioadmin storage-migration-smoke-password >/dev/null
'

scripts/storage-migrate.sh
if docker exec "$source_container" mc ls target/crucible-state >/dev/null 2>&1; then
  echo "dry run created the target state bucket" >&2
  exit 1
fi

docker exec "$source_container" sh -lc 'mc mb --ignore-existing target/crucible-artifacts && printf "unexpected\\n" | mc pipe target/crucible-artifacts/unexpected.txt'
if scripts/storage-migrate.sh --apply > /tmp/crucible-storage-migration-extra.log 2>&1; then
  echo "migration accepted an unexpected target object" >&2
  exit 1
fi
grep -q 'unexpected target object' /tmp/crucible-storage-migration-extra.log
docker exec "$source_container" mc rm target/crucible-artifacts/unexpected.txt
scripts/storage-migrate.sh --apply

for key in smoke/current.json; do
  source_hash=$(docker exec "$source_container" sh -lc "mc cat src/crucible-state/$key | sha256sum | cut -d' ' -f1")
  target_hash=$(docker exec "$source_container" sh -lc "mc cat target/crucible-state/$key | sha256sum | cut -d' ' -f1")
  test "$source_hash" = "$target_hash"
done
source_hash=$(docker exec "$source_container" sh -lc 'mc cat src/crucible-artifacts/plans/multipart.bin | sha256sum | cut -d" " -f1')
target_hash=$(docker exec "$source_container" sh -lc 'mc cat target/crucible-artifacts/plans/multipart.bin | sha256sum | cut -d" " -f1')
test "$source_hash" = "$target_hash"
docker exec "$source_container" mc version info target/crucible-state | grep -q 'enabled'
docker exec "$source_container" mc ls --recursive src/crucible-state | grep -q 'current.json'
docker exec "$source_container" mc ls --recursive src/crucible-artifacts | grep -q 'multipart.bin'
echo "storage migration smoke passed: dry-run, multipart copy, hashes, inventory rejection, state versioning, and source preservation"
