#!/usr/bin/env bash
# Fresh-install acceptance check. All first-party images must be immutable digests.
set -Eeuo pipefail

usage() { echo "usage: $0 [--pull-only] API@sha256:… UI@sha256:… RUNNER@sha256:… AGENT@sha256:…" >&2; exit 2; }
pull_only=false
if [[ ${1:-} == --pull-only ]]; then pull_only=true; shift; fi
[[ $# == 4 ]] || usage
refs=("$@")
for ref in "${refs[@]}"; do
  [[ $ref =~ ^([a-z0-9.-]+(:[0-9]+)?/)?[a-z0-9]+([._-][a-z0-9]+)*(\/[a-z0-9]+([._-][a-z0-9]+)*)*@sha256:[0-9a-f]{64}$ ]] || { echo "invalid immutable image reference" >&2; exit 2; }
done

# Validate all inputs before touching Docker. Pull each explicitly, before any
# Compose project, network or volume is created.
for ref in "${refs[@]}"; do
  if ! pull_out=$(docker pull "$ref" 2>&1); then
    if grep -Eqi 'manifest unknown|manifest not found|no matching manifest|not found' <<<"$pull_out"; then
      echo "candidate manifest missing: $ref" >&2
    else
      echo "candidate pull failed (registry authentication or transport): $ref" >&2
    fi
    exit 1
  fi
done
if $pull_only; then printf 'pulled candidate digests:\n'; printf '  %s\n' "${refs[@]}"; exit 0; fi

for tool in docker curl jq git python3 timeout; do command -v "$tool" >/dev/null || { echo "required command missing: $tool" >&2; exit 2; }; done
docker compose version >/dev/null 2>&1 || { echo "required Docker Compose plugin missing" >&2; exit 2; }
root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
tmp=$(mktemp -d "${TMPDIR:-/tmp}/crucible-install-smoke.XXXXXX")
project="ciap-smoke-$(printf '%s' "$$-$RANDOM" | sha256sum | cut -c1-10)"
network=crucible-runner
network_created=false
daemon_pid=
diag="/tmp/crucible-install-smoke-diagnostics-$project"
cleanup() {
  rc=$?
  trap - EXIT
  if [[ -n $daemon_pid ]]; then kill "$daemon_pid" 2>/dev/null || true; wait "$daemon_pid" 2>/dev/null || true; fi
  if [[ -f $tmp/compose.yml ]]; then docker compose -p "$project" --env-file "$tmp/.env" -f "$tmp/compose.yml" -f "$tmp/override.yml" down --volumes --remove-orphans >/dev/null 2>&1 || true; fi
  if $network_created; then docker network rm "$network" >/dev/null 2>&1 || true; fi
  if (( rc != 0 )); then
    mkdir -p "$diag"
    [[ -f $tmp/run-ids ]] && cp "$tmp/run-ids" "$diag/run-ids.txt"
    echo "smoke diagnostics: $diag" >&2
  else
    rm -rf -- "$diag"
  fi
  rm -rf -- "$tmp"
  exit "$rc"
}
trap cleanup EXIT

# Never attach to an install's shared runner network. This smoke owns the
# globally named network only when it was absent at entry.
if docker network inspect "$network" >/dev/null 2>&1; then echo "refusing existing Docker network: $network" >&2; exit 1; fi
# Every port is probed and published on 127.0.0.1 only: some GitHub runners hold
# 127.0.0.2:443, which blocks a wildcard bind (actions/runner-images#15496).
for port in 80 443 13000 13001 18080; do
  probe_name="${project}-port-${port}"
  if ! docker run -d --rm --name "$probe_name" -p "127.0.0.1:${port}:80" alpine:3.21 sh -c 'sleep 30' >/dev/null 2>&1; then
    docker rm -f "$probe_name" >/dev/null 2>&1 || true
    echo "required host port already in use: $port" >&2
    exit 1
  fi
  docker rm -f "$probe_name" >/dev/null 2>&1 || true
done
cp "$root/docker-compose.yml" "$tmp/compose.yml"
cp "$root/.env.example" "$tmp/.env"
mkdir -p "$tmp/deploy"
cp -a "$root/deploy/caddy" "$tmp/deploy/"
cp -a "$root/deploy/prometheus" "$tmp/deploy/"
cp -a "$root/deploy/grafana" "$tmp/deploy/"

secret() { python3 -c 'import secrets; print(secrets.token_urlsafe(36))'; }
base_secret=$(secret); db_pass=$(secret); minio_user="smoke$(printf '%s' "$project" | tr -cd 'a-z0-9' | cut -c1-20)"; minio_pass=$(secret); admin_pass=$(secret)
cat >> "$tmp/.env" <<ENV
CRUCIBLE_BASE_URL=https://localhost
CRUCIBLE_SECRET_KEY=$base_secret
POSTGRES_DB=crucible_smoke
POSTGRES_USER=crucible_smoke
POSTGRES_PASSWORD=$db_pass
MINIO_ACCESS_KEY=$minio_user
MINIO_SECRET_KEY=$minio_pass
LOCAL_AUTH_ENABLED=true
LOCAL_AUTH_EMAIL=install-smoke@example.invalid
LOCAL_AUTH_PASSWORD=$admin_pass
OIDC_ISSUER_URL=
OIDC_CLIENT_ID=
OIDC_CLIENT_SECRET=
OIDC_REDIRECT_URL=
CADDY_ACME_EMAIL=
CRUCIBLE_API_EXPOSE=127.0.0.1
CRUCIBLE_API_PORT=18080
CRUCIBLE_UI_EXPOSE=127.0.0.1
CRUCIBLE_UI_PORT=13000
CRUCIBLE_GRAFANA_PORT=13001
HTTP_PORT=127.0.0.1:80
HTTPS_PORT=127.0.0.1:443
RUNNER_API_URL=http://crucible-api:8080
RUNNER_DEFAULT_IMAGE=${refs[2]}
ENV
cat > "$tmp/override.yml" <<YAML
services:
  crucible-api:
    build: !reset null
    image: ${refs[0]}
  crucible-worker:
    build: !reset null
    image: ${refs[0]}
  crucible-ui:
    build: !reset null
    image: ${refs[1]}
  crucible-agent:
    image: ${refs[3]}
YAML

rendered=$(docker compose -p "$project" --env-file "$tmp/.env" -f "$tmp/compose.yml" -f "$tmp/override.yml" config --format json)
jq -e --arg api "${refs[0]}" --arg ui "${refs[1]}" --arg runner "${refs[2]}" '
  .services["crucible-api"].image == $api and .services["crucible-worker"].image == $api and
  .services["crucible-ui"].image == $ui and .services["crucible-worker"].environment.RUNNER_DEFAULT_IMAGE == $runner and
  ([.services[] | has("build")] | any | not)' <<<"$rendered" >/dev/null || { echo 'rendered Compose image/build assertion failed' >&2; exit 1; }
# Set only Compose-resolved deployment files in the private temp copy.
docker network create "$network" >/dev/null
network_created=true
# A fresh project label ensures down -v can only remove this invocation's volumes.
timeout 300 docker compose -p "$project" --env-file "$tmp/.env" -f "$tmp/compose.yml" -f "$tmp/override.yml" up -d --no-build --wait --wait-timeout 240
for svc in crucible-api crucible-worker crucible-ui; do
  cid=$(docker compose -p "$project" --env-file "$tmp/.env" -f "$tmp/compose.yml" -f "$tmp/override.yml" ps -q "$svc")
  [[ -n $cid ]] || { echo "service did not start: $svc" >&2; exit 1; }
  actual=$(docker inspect --format '{{.Config.Image}}' "$cid")
  case $svc in crucible-api|crucible-worker) expected=${refs[0]};; crucible-ui) expected=${refs[1]};; esac
  [[ $actual == "$expected" ]] || { echo "running image mismatch for $svc" >&2; exit 1; }
done

api=https://localhost
curl -kfsS --max-time 15 "$api/health" >/dev/null
ui_code=$(curl -kLsS --max-time 20 -o "$tmp/ui.html" -w '%{http_code}' "$api/login")
[[ $ui_code == 200 ]] || { echo "UI route returned HTTP $ui_code" >&2; exit 1; }

# Build a clean, one-commit fixture repository from only the checked out files.
fixture="$tmp/fixture"
mkdir -p "$fixture"
cp -a "$root/scripts/fixtures/install/." "$fixture/"
git -C "$fixture" init -q -b install-smoke
git -C "$fixture" config user.name 'Crucible install smoke'
git -C "$fixture" config user.email 'install-smoke@example.invalid'
git -C "$fixture" add opentofu pulumi-yaml pulumi-node pulumi-python
git -C "$fixture" commit -qm 'Install smoke fixtures'
git clone -q --bare "$fixture" "$tmp/fixture.git"
git --git-dir="$tmp/fixture.git" config daemon.uploadpack true
# Bind git-daemon to the gateway address of the isolated runner bridge.
runner_gateway=$(docker network inspect -f '{{(index .IPAM.Config 0).Gateway}}' "$network")
port=$(python3 - <<'PY'
import socket
s=socket.socket(); s.bind(("0.0.0.0",0)); print(s.getsockname()[1]); s.close()
PY
)
git daemon --reuseaddr --export-all --base-path="$tmp" --listen="$runner_gateway" --port="$port" "$tmp/fixture.git" >"$tmp/git-daemon.log" 2>&1 &
daemon_pid=$!
repo_url="git://${runner_gateway}:${port}/fixture.git"

# Login then explicitly select the org returned by the public org API. Tokens,
# passwords, request headers and env are never printed.
post_json() { curl -ksS --fail-with-body --max-time 30 -H 'content-type: application/json' "$@"; }
login=$(post_json -X POST "$api/auth/local" -d "$(jq -nc --arg e install-smoke@example.invalid --arg p "$admin_pass" '{email:$e,password:$p}')")
token=$(jq -er .access_token <<<"$login")
orgs=$(curl -ksSf --max-time 20 -H "Authorization: Bearer $token" "$api/api/v1/orgs")
org=$(jq -er '.[0].id' <<<"$orgs")
selected=$(post_json -X POST -H "Authorization: Bearer $token" "$api/api/v1/auth/switch-org" -d "$(jq -nc --arg id "$org" '{org_id:$id}')")
token=$(jq -er .access_token <<<"$selected")

api_call() { curl -ksS --fail-with-body --max-time 30 -H "Authorization: Bearer $token" -H 'content-type: application/json' "$@"; }
wait_status() {
  local rid=$1 desired=$2 deadline=$((SECONDS+900)) status
  while (( SECONDS < deadline )); do
    status=$(api_call "$api/api/v1/runs/$rid" | jq -r .status)
    case $status in
      "$desired") return 0;;
      failed|canceled|discarded|pending_approval)
        echo "run $rid entered unexpected state $status" >&2
        mkdir -p "$diag"
        printf '%s %s\n' "$rid" "$status" >> "$diag/failures.txt"
        timeout 15 curl -ksS --max-time 14 -H "Authorization: Bearer $token" "$api/api/v1/runs/$rid/logs" -o "$tmp/$rid.failure.sse" || true
        if [[ -f $tmp/$rid.failure.sse ]]; then
          sed -e "s/$admin_pass/[redacted]/g" -e "s/$base_secret/[redacted]/g" -e "s/$db_pass/[redacted]/g" -e "s/$minio_pass/[redacted]/g" "$tmp/$rid.failure.sse" | grep -Ei 'error|failed|traceback|exception|assertion|not found|fatal' | grep -Eiv 'secret|password|token|checkpoint|deployment|authorization|credential' | tail -40 > "$diag/$rid.errors.log" || true
          cat "$diag/$rid.errors.log" >&2
        fi
        return 1;;
      finished) [[ $desired == finished ]] && return 0; echo "run $rid finished before confirmation" >&2; return 1;;
      unconfirmed) [[ $desired == unconfirmed ]] && return 0;;
      queued|preparing|planning|applying|confirmed) ;;
      *) echo "run $rid entered unexpected state $status" >&2; return 1;;
    esac
    sleep 3
  done
  echo "timeout waiting for run $rid to reach $desired" >&2; return 1
}
create_plan() {
  local sid=$1 type=$2 rid
  rid=$(api_call -X POST "$api/api/v1/stacks/$sid/runs" -d "$(jq -nc --arg t "$type" '{type:$t}')" | jq -er .id)
  echo "$rid $type" >> "$tmp/run-ids"
  echo "run id: $rid ($type)"
  wait_status "$rid" unconfirmed
  timeout 30 curl -ksSf --max-time 28 -H "Authorization: Bearer $token" "$api/api/v1/runs/$rid/logs" -o "$tmp/$rid.plan.log" || true
  grep -Fq "image=${refs[2]}" "$tmp/$rid.plan.log" || { echo "run $rid plan log did not record requested runner digest" >&2; return 1; }
  LAST_RUN_ID=$rid
}
for spec in 'opentofu:opentofu' 'pulumi-yaml:pulumi' 'pulumi-node:pulumi' 'pulumi-python:pulumi'; do
  rootdir=${spec%%:*}; tool=${spec#*:}
  stack=$(api_call -X POST "$api/api/v1/stacks" -d "$(jq -nc --arg n "install-$rootdir" --arg t "$tool" --arg u "$repo_url" --arg r "$rootdir" '{name:$n,tool:$t,repo_url:$u,repo_branch:"install-smoke",project_root:$r,auto_apply:false}')")
  sid=$(jq -er .id <<<"$stack")
  if [[ $tool == pulumi ]]; then
    api_call -X PUT "$api/api/v1/stacks/$sid/env" -d "$(jq -nc --arg v "install-smoke-$(secret)" '{name:"PULUMI_CONFIG_PASSPHRASE",value:$v,is_secret:true}')" >/dev/null
  fi
  echo "stack id: $sid ($rootdir)"
  create_plan "$sid" tracked
  plan_id=$LAST_RUN_ID
  api_call -X POST "$api/api/v1/runs/$plan_id/confirm" -d '{}' >/dev/null
  wait_status "$plan_id" finished
  timeout 30 curl -ksSf --max-time 28 -H "Authorization: Bearer $token" "$api/api/v1/runs/$plan_id/logs" -o "$tmp/$plan_id.apply.log" || true
  grep -Fq "image=${refs[2]}" "$tmp/$plan_id.apply.log" || { echo "apply $plan_id runner digest mismatch" >&2; exit 1; }
  grep -Eqi 'Apply complete|Resources:|succeeded|update' "$tmp/$plan_id.apply.log" || { echo "apply $plan_id lacks terminal evidence" >&2; exit 1; }
  if [[ $tool == pulumi ]]; then
    state=$(api_call "$api/api/v1/stacks/$sid/pulumi-state")
    jq -e '.exists == true and .resource_count > 0' <<<"$state" >/dev/null || { echo "Pulumi checkpoint missing resources after apply ($sid)" >&2; exit 1; }
    api_call "$api/api/v1/stacks/$sid/pulumi-state/checkpoint" > "$tmp/$sid.applied-checkpoint.json"
    jq -e '(.deployment.resources // []) | length > 0' "$tmp/$sid.applied-checkpoint.json" >/dev/null || { echo "Pulumi export has no resources after apply ($sid)" >&2; exit 1; }
    if [[ $rootdir == pulumi-yaml ]]; then
      jq -e 'any(.deployment.resources[]; .type == "random:index/randomPet:RandomPet" and (.outputs.id | type == "string" and length > 0))' "$tmp/$sid.applied-checkpoint.json" >/dev/null || { echo "YAML RandomPet id missing from applied checkpoint ($sid)" >&2; exit 1; }
    else
      jq -e 'any(.deployment.resources[]; .type == "pulumi:pulumi:Stack" and .outputs.marker == "crucible-install-smoke")' "$tmp/$sid.applied-checkpoint.json" >/dev/null || { echo "Pulumi marker output missing from applied checkpoint ($sid)" >&2; exit 1; }
    fi
    checkpoint_before=$(jq -cS '(.deployment.resources // []) | map({urn,type,id,outputs}) | sort_by(.urn)' "$tmp/$sid.applied-checkpoint.json" | sha256sum | cut -d' ' -f1)
    if [[ $rootdir == pulumi-yaml ]]; then
      yaml_id_before=$(jq -er '(.deployment.resources[] | select(.type == "random:index/randomPet:RandomPet") | .outputs.id) // .deployment.outputs.markerId.value' "$tmp/$sid.applied-checkpoint.json")
    fi
  else
    state=$(api_call "$api/api/v1/stacks/$sid/state/resources")
    jq -e 'any(.[]; .address == "terraform_data.install_smoke")' <<<"$state" >/dev/null || { echo "OpenTofu resource missing from state after apply ($sid)" >&2; exit 1; }
  fi
  if [[ $tool == pulumi ]]; then
    create_plan "$sid" tracked
    preview_id=$LAST_RUN_ID
    grep -Eqi 'create=0 update=0 delete=0|no changes|0 changes' "$tmp/$preview_id.plan.log" || { echo "Pulumi fresh-run preview $preview_id was not a no-change preview" >&2; exit 1; }
    api_call -X POST "$api/api/v1/runs/$preview_id/discard" -d '{}' >/dev/null
    api_call "$api/api/v1/stacks/$sid/pulumi-state/checkpoint" > "$tmp/$sid.preview-checkpoint.json"
    checkpoint_after=$(jq -cS '(.deployment.resources // []) | map({urn,type,id,outputs}) | sort_by(.urn)' "$tmp/$sid.preview-checkpoint.json" | sha256sum | cut -d' ' -f1)
    [[ $checkpoint_before == "$checkpoint_after" ]] || { echo "Pulumi checkpoint changed across fresh-run preview ($sid)" >&2; exit 1; }
    if [[ $rootdir == pulumi-yaml ]]; then
      yaml_id_after=$(jq -er '(.deployment.resources[] | select(.type == "random:index/randomPet:RandomPet") | .outputs.id) // .deployment.outputs.markerId.value' "$tmp/$sid.preview-checkpoint.json")
      [[ $yaml_id_before == "$yaml_id_after" ]] || { echo "YAML random pet id changed across fresh-run preview" >&2; exit 1; }
    fi
  fi
  create_plan "$sid" destroy
  destroy_id=$LAST_RUN_ID
  api_call -X POST "$api/api/v1/runs/$destroy_id/confirm" -d '{}' >/dev/null
  wait_status "$destroy_id" finished
  timeout 30 curl -ksSf --max-time 28 -H "Authorization: Bearer $token" "$api/api/v1/runs/$destroy_id/logs" -o "$tmp/$destroy_id.destroy.log" || true
  grep -Fq "image=${refs[2]}" "$tmp/$destroy_id.destroy.log" || { echo "destroy $destroy_id runner digest mismatch" >&2; exit 1; }
  grep -Eqi 'Destroy complete|Resources:|succeeded|delete' "$tmp/$destroy_id.destroy.log" || { echo "destroy $destroy_id lacks terminal evidence" >&2; exit 1; }
  if [[ $tool == pulumi ]]; then
    state=$(api_call "$api/api/v1/stacks/$sid/pulumi-state")
    jq -e '(.exists != true) or (.resource_count == 0)' <<<"$state" >/dev/null || { echo "Pulumi resources remain after destroy ($sid)" >&2; exit 1; }
    checkpoint_code=$(curl -ksS --max-time 20 -H "Authorization: Bearer $token" -o "$tmp/$sid.destroy-checkpoint.json" -w '%{http_code}' "$api/api/v1/stacks/$sid/pulumi-state/checkpoint")
    if [[ $checkpoint_code == 200 ]]; then
      jq -e 'all((.deployment.resources // [])[]; .type != "random:index/randomPet:RandomPet" and .type != "crucible:install:Smoke")' "$tmp/$sid.destroy-checkpoint.json" >/dev/null || { echo "Pulumi resource remains in exported state after destroy ($sid)" >&2; exit 1; }
    elif [[ $checkpoint_code != 404 ]]; then
      echo "Pulumi state export after destroy returned HTTP $checkpoint_code" >&2; exit 1
    fi
  else
    state=$(api_call "$api/api/v1/stacks/$sid/state/resources")
    jq -e 'all(.[]; .address != "terraform_data.install_smoke")' <<<"$state" >/dev/null || { echo "OpenTofu resource remains after destroy ($sid)" >&2; exit 1; }
  fi
done
printf 'install smoke passed; digests:\n'; printf '  %s\n' "${refs[@]}"
