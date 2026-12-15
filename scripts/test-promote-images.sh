#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
# Real manifest-promotion tests against an isolated registry; no GHCR writes.
set -Eeuo pipefail

for tool in docker docker-compose curl jq git python3 sha256sum; do
  if [[ $tool == docker-compose ]]; then continue; fi
  command -v "$tool" >/dev/null || { echo "test-promote-images: missing $tool" >&2; exit 2; }
done
docker buildx version >/dev/null

work=$(mktemp -d "${TMPDIR:-/tmp}/crucible-promote-test.XXXXXX")
project="promote-test-$RANDOM-$$"
registry_id=
builder_name="${project}-builder"
cleanup() {
  rc=$?
  trap - EXIT
  if [[ -n $registry_id ]]; then docker rm -f "$registry_id" >/dev/null 2>&1 || true; fi
  docker buildx rm "$builder_name" >/dev/null 2>&1 || true
  rm -rf -- "$work"
  exit "$rc"
}
trap cleanup EXIT

registry_id=$(docker run -d --rm --name "$project" -p 127.0.0.1::5000 registry:2)
port=$(docker port "$registry_id" 5000/tcp | sed -E 's/.*:([0-9]+)$/\1/' | head -n1)
[[ $port =~ ^[0-9]+$ ]] || { echo 'test-promote-images: registry did not publish a port' >&2; exit 1; }
host="127.0.0.1:$port"
for _ in $(seq 1 60); do curl -fsS "http://$host/v2/" >/dev/null && break; sleep 1; done
curl -fsS "http://$host/v2/" >/dev/null
docker buildx create --name "$builder_name" --driver docker-container --driver-opt network=host >/dev/null

# Scratch-only programs need no network, credentials, or emulation. The third
# source is built for two platforms to exercise OCI index digest preservation.
mkdir -p "$work/context"
printf 'smoke fixture\n' > "$work/context/marker"
cat >"$work/context/Dockerfile" <<'DOCKERFILE'
ARG MARKER=base
FROM scratch
ARG MARKER
LABEL org.opencontainers.image.title="promotion-test-${MARKER}"
COPY marker /marker
DOCKERFILE
images=(crucible-iap-api crucible-iap-ui crucible-iap-runner crucible-agent)
refs=()
assert_empty_tags() {
  local image=$1 status
  status=$(curl -sS -o "$work/tags.json" -w '%{http_code}' "http://$host/v2/forged-in-feathers-technology/$image/tags/list")
  if [[ $status == 200 ]]; then
    jq -e '(.tags == null) or (.tags | length == 0)' "$work/tags.json" >/dev/null || { echo "test-promote-images: unexpected tags for $image" >&2; return 1; }
  elif [[ $status == 404 ]]; then
    # The Registry API reports NAME_UNKNOWN for a repository that contains
    # only digest-addressed manifests and has never had a tag.
    jq -e 'any(.errors[]?; .code == "NAME_UNKNOWN")' "$work/tags.json" >/dev/null || { cat "$work/tags.json" >&2; return 1; }
  else
    echo "test-promote-images: tag-list endpoint returned HTTP $status for $image" >&2
    return 1
  fi
}
for i in "${!images[@]}"; do
  name="$host/forged-in-feathers-technology/${images[$i]}"
  metadata_file="$work/build-$i.json"
  platforms=linux/amd64
  marker="candidate-$i"
  [[ $i != 2 ]] || platforms=linux/amd64,linux/arm64
  docker buildx build --builder "$builder_name" --platform "$platforms" --build-arg "MARKER=$marker" \
    --provenance=false --metadata-file "$metadata_file" \
    --output "type=image,name=$name,push-by-digest=true,name-canonical=true,push=true" \
    "$work/context" >/dev/null
  digest=$(jq -er '.["containerimage.digest"]' "$metadata_file")
  [[ $digest =~ ^sha256:[0-9a-f]{64}$ ]] || { echo 'test-promote-images: Buildx did not return a digest' >&2; exit 1; }
  refs+=("$name@$digest")
  assert_empty_tags "${images[$i]}" || { echo 'test-promote-images: by-digest build created a tag' >&2; exit 1; }
done

# Local canonical main remote used by the script's two current-head checks.
git -C "$work" init -q -b main
git -C "$work" config user.name 'Promotion test'
git -C "$work" config user.email 'promotion-test@example.invalid'
printf 'one\n' > "$work/head.txt"
git -C "$work" add head.txt
git -C "$work" commit -qm one
main_sha=$(git -C "$work" rev-parse HEAD)
mkdir -p "$work/remotes"
git clone -q --bare "$work" "$work/remotes/main.git"
remote="file://$work/remotes/main.git"
event_sha=$main_sha

metadata_edge=()
metadata_release=()
for image in "${images[@]}"; do
  prefix="$host/forged-in-feathers-technology/$image"
  metadata_edge+=("$prefix:edge")
  metadata_release+=("$(printf '%s\n' "$prefix:1.2.4" "$prefix:1.2" "$prefix:latest")")
done
call_promote() {
  local mode=$1 ref=$2 sha=$3
  shift 3
  PROMOTE_REGISTRY_HOST="$host" PROMOTE_MAIN_REMOTE="$remote" \
    bash "$(dirname "$0")/promote-images.sh" "$mode" "$ref" "$sha" \
      "${refs[@]}" "$@"
}

# Superseded main returns the dedicated skip code and writes no aliases.
printf 'two\n' >> "$work/head.txt"
git -C "$work" add head.txt
git -C "$work" commit -qm two
git -C "$work" push -q "$work/remotes/main.git" main
if call_promote edge refs/heads/main "$event_sha" "${metadata_edge[@]}" >"$work/stale.out" 2>&1; then
  echo 'test-promote-images: stale main unexpectedly promoted' >&2; exit 1
else
  rc=$?
  [[ $rc == 75 ]] || { cat "$work/stale.out" >&2; echo 'test-promote-images: stale main returned the wrong result' >&2; exit 1; }
fi
for image in "${images[@]}"; do
  assert_empty_tags "$image" || { echo 'test-promote-images: stale main wrote a tag' >&2; exit 1; }
done
main_sha=$(git -C "$work" rev-parse HEAD)
echo 'PASS stale main skips all mutable writes'

# Missing tested manifest fails before aliases are created.
missing_refs=("${refs[@]}")
missing_refs[1]="${refs[1]%@*}@sha256:$(printf '%064d' 0)"
if PROMOTE_REGISTRY_HOST="$host" PROMOTE_MAIN_REMOTE="$remote" \
  bash "$(dirname "$0")/promote-images.sh" edge refs/heads/main "$main_sha" \
    "${missing_refs[@]}" "${metadata_edge[@]}" >"$work/missing.out" 2>&1; then
  echo 'test-promote-images: missing candidate unexpectedly promoted' >&2; exit 1
fi
for image in "${images[@]}"; do
  assert_empty_tags "$image" || { echo 'test-promote-images: missing candidate wrote a tag' >&2; exit 1; }
done
echo 'PASS missing candidate fails before writes'

# Fail the second create after one real alias is written. Retry must finish the
# tuple and every edge alias must resolve to the originally tested digest.
real_docker=$(command -v docker)
cat >"$work/docker" <<'DOCKER_WRAPPER'
#!/usr/bin/env bash
if [[ ${1:-} == buildx && ${2:-} == imagetools && ${3:-} == create ]]; then
  n=0; [[ -f $PROMOTE_CREATE_COUNT ]] && n=$(cat "$PROMOTE_CREATE_COUNT")
  n=$((n + 1)); echo "$n" > "$PROMOTE_CREATE_COUNT"
  if [[ $n == 2 ]]; then echo 'injected disposable registry failure' >&2; exit 1; fi
fi
exec "$REAL_DOCKER" "$@"
DOCKER_WRAPPER
chmod +x "$work/docker"
: > "$work/create-count"
if DOCKER="$work/docker" REAL_DOCKER="$real_docker" PROMOTE_CREATE_COUNT="$work/create-count" \
  PROMOTE_REGISTRY_HOST="$host" PROMOTE_MAIN_REMOTE="$remote" \
  bash "$(dirname "$0")/promote-images.sh" edge refs/heads/main "$main_sha" \
    "${refs[@]}" "${metadata_edge[@]}" >"$work/partial.out" 2>&1; then
  echo 'test-promote-images: injected partial failure unexpectedly passed' >&2; exit 1
fi
[[ $(cat "$work/create-count") == 2 ]] || { cat "$work/partial.out" >&2; echo 'test-promote-images: injected failure did not occur after a write' >&2; exit 1; }
PROMOTE_REGISTRY_HOST="$host" PROMOTE_MAIN_REMOTE="$remote" \
  bash "$(dirname "$0")/promote-images.sh" edge refs/heads/main "$main_sha" \
    "${refs[@]}" "${metadata_edge[@]}" >/dev/null
for i in "${!images[@]}"; do
  target="$host/forged-in-feathers-technology/${images[$i]}:edge"
  raw="$work/tag-$i.json"
  docker buildx imagetools inspect --raw "$target" > "$raw"
  actual="sha256:$(sha256sum "$raw" | awk '{print $1}')"
  [[ $actual == "${refs[$i]##*@}" ]] || { echo "test-promote-images: edge digest mismatch for ${images[$i]}" >&2; exit 1; }
  source_raw="$work/source-$i.json"
  docker buildx imagetools inspect --raw "${refs[$i]}" > "$source_raw"
  if [[ $i == 2 ]]; then
    jq -e '.manifests | length == 2' "$source_raw" >/dev/null
    jq -e '.manifests | length == 2' "$raw" >/dev/null
  else
    jq -e 'has("manifests") | not' "$source_raw" >/dev/null
    jq -e 'has("manifests") | not' "$raw" >/dev/null
  fi
done
echo 'PASS retry, aliases, single manifests and OCI index preserve source digests'

# A conflicting existing immutable version is detected in the complete
# preflight, before any other image receives a release alias.
mkdir -p "$work/alt"
cp "$work/context/Dockerfile" "$work/alt/Dockerfile"
cp "$work/context/marker" "$work/alt/marker"
alt_meta="$work/alt.json"
alt_name="$host/forged-in-feathers-technology/${images[0]}"
docker buildx build --builder "$builder_name" --platform linux/amd64 --build-arg MARKER=conflict --metadata-file "$alt_meta" \
  --output "type=image,name=$alt_name,push-by-digest=true,name-canonical=true,push=true" "$work/alt" >/dev/null
alt_digest=$(jq -er '.["containerimage.digest"]' "$alt_meta")
alt_ref="$alt_name@$alt_digest"
conflict="$host/forged-in-feathers-technology/${images[0]}:1.2.3"
docker buildx imagetools create --prefer-index=false --tag "$conflict" "$alt_ref" >/dev/null
conflict_metas=()
for image in "${images[@]}"; do
  prefix="$host/forged-in-feathers-technology/$image"
  conflict_metas+=("$(printf '%s\n' "$prefix:1.2.3" "$prefix:1.2" "$prefix:latest")")
done
conflict_refs=("${refs[@]}")
if PROMOTE_REGISTRY_HOST="$host" PROMOTE_MAIN_REMOTE="$remote" \
  bash "$(dirname "$0")/promote-images.sh" release refs/tags/v1.2.3 "$main_sha" \
    "${conflict_refs[@]}" "${conflict_metas[@]}" >"$work/conflict.out" 2>&1; then
  echo 'test-promote-images: conflicting immutable version unexpectedly passed' >&2; exit 1
fi
for image in "${images[@]:1}"; do
  tags=$(curl -fsS "http://$host/v2/forged-in-feathers-technology/$image/tags/list")
  jq -e '(.tags == null) or ([.tags[] | select(. == "1.2" or . == "latest" or . == "1.2.3")] | length == 0)' <<<"$tags" >/dev/null || { echo 'test-promote-images: immutable conflict wrote other release tags' >&2; exit 1; }
done
echo 'PASS conflicting immutable version refuses before any tuple writes'

# Matching version tags and safe retries are no-op successes.
call_promote release refs/tags/v1.2.4 "$main_sha" "${metadata_release[@]}" >/dev/null
call_promote release refs/tags/v1.2.4 "$main_sha" "${metadata_release[@]}" >/dev/null
for i in "${!images[@]}"; do
  for tag in 1.2.4 1.2 latest; do
    target="$host/forged-in-feathers-technology/${images[$i]}:$tag"
    docker buildx imagetools inspect --raw "$target" > "$work/release.json"
    actual="sha256:$(sha256sum "$work/release.json" | awk '{print $1}')"
    [[ $actual == "${refs[$i]##*@}" ]] || { echo "test-promote-images: release digest mismatch for ${images[$i]}:$tag" >&2; exit 1; }
  done
done
echo 'PASS release aliases resolve to tested digests and matching-tag rerun is safe'

# Exercise the separate-auth legacy copy flow. Empty auth files are valid for
# this anonymous disposable registry; CI supplies two independent GHCR logins.
printf '{}\n' > "$work/source-auth.json"
printf '{}\n' > "$work/dest-auth.json"
legacy_metas=()
for i in "${!images[@]}"; do
  legacy_metas+=("$(printf '%s\n' \
    "$host/forged-in-feathers-technology/${images[$i]}:1.2.4" \
    "$host/forged-in-feathers-technology/${images[$i]}:1.2" \
    "$host/forged-in-feathers-technology/${images[$i]}:latest")")
done
if command -v skopeo >/dev/null; then
  skopeo_bin=$(command -v skopeo)
else
  # The test shim maps the same separate-auth copy contract onto Buildx for a
  # minimal local host without skopeo. CI installs and uses real skopeo.
  skopeo_bin="$work/skopeo"
  cat >"$skopeo_bin" <<'SKOPEO_SHIM'
#!/usr/bin/env bash
if [[ $1 == inspect ]]; then
  shift
  while [[ $1 == --* ]]; do if [[ $1 == --authfile ]]; then shift 2; else shift; fi; done
  ref=${1#docker://}
  exec "$REAL_DOCKER" buildx imagetools inspect --raw "$ref"
fi
if [[ $1 == copy ]]; then
  shift
  while [[ $1 == --* ]]; do
    case $1 in --src-authfile|--dest-authfile) shift 2;; --all|--preserve-digests) shift;; *) shift;; esac
  done
  src=${1#docker://}; dst=${2#docker://}
  exec "$REAL_DOCKER" buildx imagetools create --prefer-index=false --tag "$dst" "$src"
fi
exit 2
SKOPEO_SHIM
  chmod +x "$skopeo_bin"
fi
REAL_DOCKER="$real_docker" SKOPEO="$skopeo_bin" SKOPEO_TLS_VERIFY=false SOURCE_AUTHFILE="$work/source-auth.json" DEST_AUTHFILE="$work/dest-auth.json" \
  PROMOTE_REGISTRY_HOST="$host" PROMOTE_MAIN_REMOTE="$remote" \
  bash "$(dirname "$0")/promote-images.sh" legacy refs/tags/v1.2.4 "$main_sha" \
    "${refs[@]}" "${legacy_metas[@]}" >/dev/null
for i in "${!images[@]}"; do
  target="$host/ponack/${images[$i]}:1.2.4"
  docker buildx imagetools inspect --raw "$target" > "$work/legacy.json"
  actual="sha256:$(sha256sum "$work/legacy.json" | awk '{print $1}')"
  [[ $actual == "${refs[$i]##*@}" ]] || { echo "test-promote-images: legacy digest mismatch for ${images[$i]}" >&2; exit 1; }
done
echo 'PASS legacy copies use the tested digest tuple'

echo 'test-promote-images: OK'
