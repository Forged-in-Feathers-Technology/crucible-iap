#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
# Promote only the four immutable image refs that passed the install test.
set -Eeuo pipefail

usage() {
  echo "usage: $0 <edge|release|legacy> EVENT_REF EVENT_SHA API_REF UI_REF RUNNER_REF AGENT_REF TAGS_API TAGS_UI TAGS_RUNNER TAGS_AGENT" >&2
  exit 2
}
[[ $# == 11 ]] || usage
mode=$1; event_ref=$2; event_sha=$3
shift 3
refs=("$1" "$2" "$3" "$4")
metadata=("$5" "$6" "$7" "$8")
images=(crucible-iap-api crucible-iap-ui crucible-iap-runner crucible-agent)
registry=${PROMOTE_REGISTRY_HOST:-ghcr.io}
owner=forged-in-feathers-technology
legacy_owner=ponack
docker_bin=${DOCKER:-docker}
skopeo_bin=${SKOPEO:-skopeo}
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT

[[ $registry =~ ^[a-z0-9.-]+(:[0-9]+)?$ ]] || { echo "error: invalid registry host" >&2; exit 2; }
[[ $event_sha =~ ^[0-9a-f]{40}$ ]] || { echo "error: invalid event commit SHA" >&2; exit 2; }
case "$mode:$event_ref" in
  edge:refs/heads/main) ;;
  release:refs/tags/v*)
    version=${event_ref#refs/tags/v}
    [[ $version =~ ^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]] || { echo "error: invalid release ref" >&2; exit 2; }
    ;;
  legacy:refs/heads/main) ;;
  legacy:refs/tags/v*)
    version=${event_ref#refs/tags/v}
    [[ $version =~ ^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]] || { echo "error: invalid release ref" >&2; exit 2; }
    ;;
  *) usage;;
esac
[[ $mode == edge || $mode == release || $mode == legacy ]] || usage

# Validate sources and metadata tag lists before querying or mutating a registry.
for i in "${!images[@]}"; do
  prefix="$registry/$owner/${images[$i]}@"
  case "${refs[$i]}" in
    "$prefix"*) digest=${refs[$i]#"$prefix"} ;;
    *) echo "error: source $((i + 1)) is not the expected ${images[$i]} digest ref" >&2; exit 2;;
  esac
  [[ $digest =~ ^sha256:[0-9a-f]{64}$ ]] || { echo "error: source $((i + 1)) has an invalid digest" >&2; exit 2; }
done

parse_tags() {
  local i=$1 line prefix tag
  local -a parsed=()
  prefix="$registry/$owner/${images[$i]}:"
  while IFS= read -r line; do
    line=${line%$'\r'}
    [[ -n $line ]] || continue
    case "$line" in
      "$prefix"*) tag=${line#"$prefix"} ;;
      *) echo "error: metadata contains an unexpected image ref for ${images[$i]}" >&2; return 2;;
    esac
    [[ $tag =~ ^[a-zA-Z0-9_][a-zA-Z0-9_.-]{0,127}$ ]] || { echo "error: invalid target tag" >&2; return 2; }
    for previous in "${parsed[@]}"; do
      [[ $previous != "$tag" ]] || { echo "error: duplicate target tag" >&2; return 2; }
    done
    parsed+=("$tag")
  done <<<"${metadata[$i]}"
  [[ ${#parsed[@]} -gt 0 ]] || { echo "error: metadata produced no target tags for ${images[$i]}" >&2; return 2; }
  PARSED_TAGS=("${parsed[@]}")
}

declare -a target_tags=()
for i in "${!images[@]}"; do
  parse_tags "$i"
  if [[ $i == 0 ]]; then
    target_tags=("${PARSED_TAGS[@]}")
  else
    [[ ${#PARSED_TAGS[@]} == ${#target_tags[@]} ]] || { echo "error: image metadata tag sets differ" >&2; exit 2; }
    for tag in "${target_tags[@]}"; do
      found=false
      for candidate in "${PARSED_TAGS[@]}"; do [[ $candidate == "$tag" ]] && found=true; done
      $found || { echo "error: image metadata tag sets differ" >&2; exit 2; }
    done
  fi
done

has_tag() { local want=$1 candidate; for candidate in "${target_tags[@]}"; do [[ $candidate == "$want" ]] && return 0; done; return 1; }
if [[ $mode == edge || ( $mode == legacy && $event_ref == refs/heads/main ) ]]; then
  [[ ${#target_tags[@]} == 1 ]] && has_tag edge || { echo "error: main publication may target only edge" >&2; exit 2; }
else
  minor=${version%.*}
  has_tag "$version" && has_tag latest || { echo "error: release metadata must include the full version and latest" >&2; exit 2; }
  for tag in "${target_tags[@]}"; do
    [[ $tag == "$version" || $tag == latest || $tag == "$minor" ]] || { echo "error: release metadata contains a disallowed tag" >&2; exit 2; }
  done
fi

# Buildx's registry client reports a missing tag/manifest as the exact terminal
# form `ERROR: <reference>: not found`; transport and auth failures use other
# messages and must never be treated as empty destinations.
missing_error() { grep -Eqi 'manifest unknown|manifest not found|no such manifest|(^|[[:space:]])ERROR: .+: not found([[:space:]]|$)' "$1"; }
resolve_docker() {
  local ref=$1 dest=$2 err="$work/inspect.err"
  if "$docker_bin" buildx imagetools inspect --raw "$ref" >"$dest" 2>"$err"; then
    RESOLVED="sha256:$(sha256sum "$dest" | awk '{print $1}')"
    return 0
  fi
  if missing_error "$err"; then return 4; fi
  echo "error: registry lookup failed for $ref: $(head -n1 "$err")" >&2
  return 1
}
resolve_skopeo() {
  local ref=$1 auth=$2 dest=$3 err="$work/inspect.err"
  local -a tls_args=()
  [[ ${SKOPEO_TLS_VERIFY:-true} == false ]] && tls_args+=(--tls-verify=false)
  if "$skopeo_bin" inspect --raw --authfile "$auth" "${tls_args[@]}" "docker://$ref" >"$dest" 2>"$err"; then
    RESOLVED="sha256:$(sha256sum "$dest" | awk '{print $1}')"
    return 0
  fi
  if missing_error "$err"; then return 4; fi
  echo "error: registry lookup failed for $ref: $(head -n1 "$err")" >&2
  return 1
}
check_main_head() {
  local current
  local remote=${PROMOTE_MAIN_REMOTE:-https://github.com/Forged-in-Feathers-Technology/crucible-iap.git}
  if ! current=$(git ls-remote "$remote" refs/heads/main); then
    echo "error: failed to query canonical main HEAD" >&2
    return 1
  fi
  current=${current%%$'\t'*}
  [[ $current =~ ^[0-9a-f]{40}$ ]] || { echo "error: canonical main HEAD response was invalid" >&2; return 1; }
  if [[ $current != "$event_sha" ]]; then
    echo "notice: main publication superseded (event=$event_sha current=$current)" >&2
    return 75
  fi
}

# For legacy copies, credentials are deliberately separate: GITHUB_TOKEN reads
# the private tested source, while LEGACY_GHCR_TOKEN writes the old namespace.
if [[ $mode == legacy ]]; then
  source_auth=${SOURCE_AUTHFILE:-}
  dest_auth=${DEST_AUTHFILE:-}
  [[ -n $source_auth && -f $source_auth && -n $dest_auth && -f $dest_auth ]] || { echo "error: separate source and destination auth files are required" >&2; exit 2; }
  command -v "$skopeo_bin" >/dev/null || { echo "error: skopeo is required for authenticated legacy replication" >&2; exit 2; }
  if [[ $event_ref == refs/heads/main ]]; then
    check_main_head || { rc=$?; [[ $rc == 75 ]] && exit 75; exit "$rc"; }
  fi
  sources=()
  for i in "${!images[@]}"; do
    if ! resolve_skopeo "${refs[$i]}" "$source_auth" "$work/source-$i.json"; then
      echo "error: tested source is missing or unreadable" >&2
      exit 1
    fi
    [[ $RESOLVED == "${refs[$i]##*@}" ]] || { echo "error: source digest mismatch" >&2; exit 1; }
    sources+=("$RESOLVED")
  done
  targets=()
  expected=()
  needs_write=()
  mutable=false
  [[ $event_ref == refs/heads/main ]] && mutable=true
  for i in "${!images[@]}"; do
    for tag in "${target_tags[@]}"; do
      dst="$registry/$legacy_owner/${images[$i]}:$tag"
      if resolve_skopeo "$dst" "$dest_auth" "$work/dest.json"; then
        current=$RESOLVED
        if ! $mutable && [[ $tag == "$version" && $current != "${sources[$i]}" ]]; then
          echo "error: immutable legacy version tag conflicts with tested digest: $dst" >&2
          exit 1
        fi
      else
        rc=$?
        [[ $rc == 4 ]] || exit "$rc"
        current=""
      fi
      targets+=("$dst")
      expected+=("${sources[$i]}")
      if $mutable || [[ -z $current || ( $tag != "$version" && $current != "${sources[$i]}" ) ]]; then needs_write+=("yes"); else needs_write+=("no"); fi
    done
  done
  for i in "${!targets[@]}"; do
    if [[ ${needs_write[$i]} == yes ]]; then
      tls_copy_args=()
      [[ ${SKOPEO_TLS_VERIFY:-true} == false ]] && tls_copy_args+=(--src-tls-verify=false --dest-tls-verify=false)
      "$skopeo_bin" copy --all --preserve-digests --src-authfile "$source_auth" --dest-authfile "$dest_auth" "${tls_copy_args[@]}" \
        "docker://${refs[$((i / ${#target_tags[@]}))]}" "docker://${targets[$i]}"
    fi
    if ! resolve_skopeo "${targets[$i]}" "$dest_auth" "$work/dest.json"; then echo "error: legacy target could not be read back" >&2; exit 1; fi
    [[ $RESOLVED == "${expected[$i]}" ]] || { echo "error: legacy target digest mismatch: ${targets[$i]}" >&2; exit 1; }
  done
  echo "PROMOTED legacy ${#targets[@]} tag(s)"
  exit 0
fi

# Query main immediately while holding the workflow concurrency lock so stale
# events exit before registry preflight; query again immediately before writes.
if [[ $mode == edge ]]; then
  check_main_head || { rc=$?; [[ $rc == 75 ]] && exit 75; exit "$rc"; }
fi

# Validate every source is present by the expected digest before destination
# preflight, then preflight the whole immutable release tuple before writing.
source_digests=()
for i in "${!images[@]}"; do
  if ! resolve_docker "${refs[$i]}" "$work/source.json"; then
    echo "error: tested source is missing or unreadable: ${images[$i]}" >&2
    exit 1
  fi
  [[ $RESOLVED == "${refs[$i]##*@}" ]] || { echo "error: source digest mismatch for ${images[$i]}" >&2; exit 1; }
  source_digests+=("$RESOLVED")
done

targets=()
expected=()
needs_write=()
for i in "${!images[@]}"; do
  for tag in "${target_tags[@]}"; do
    target="$registry/$owner/${images[$i]}:$tag"
    if resolve_docker "$target" "$work/target.json"; then
      current=$RESOLVED
      if [[ $mode == release && $tag == "$version" && $current != "${source_digests[$i]}" ]]; then
        echo "error: immutable release version tag conflicts with tested digest: $target" >&2
        exit 1
      fi
    else
      rc=$?
      [[ $rc == 4 ]] || exit "$rc"
      current=""
    fi
    targets+=("$target")
    expected+=("${source_digests[$i]}")
    if [[ $mode == edge || -z $current || $current != "${source_digests[$i]}" ]]; then needs_write+=(yes); else needs_write+=(no); fi
  done
done

# This is the final current-main check before any mutable edge writes.
if [[ $mode == edge ]]; then
  check_main_head || { rc=$?; [[ $rc == 75 ]] && exit 75; exit "$rc"; }
fi

for i in "${!targets[@]}"; do
  if [[ ${needs_write[$i]} == yes ]]; then
    "$docker_bin" buildx imagetools create --prefer-index=false --tag "${targets[$i]}" "${refs[$((i / ${#target_tags[@]}))]}"
  fi
  if ! resolve_docker "${targets[$i]}" "$work/target.json"; then echo "error: promoted target could not be read back" >&2; exit 1; fi
  [[ $RESOLVED == "${expected[$i]}" ]] || { echo "error: promoted digest mismatch: ${targets[$i]}" >&2; exit 1; }
done

echo "PROMOTED ${#targets[@]} canonical tag(s)"
