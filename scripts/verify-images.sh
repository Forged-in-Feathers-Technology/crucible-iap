#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
#
# Verifies the signature and the CycloneDX SBOM attestation of all four Crucible
# images published to ghcr.io/forged-in-feathers-technology, and exits non-zero
# when any image has no signature or no attestation.
#
# Usage: scripts/verify-images.sh <version|edge>
#   scripts/verify-images.sh 0.10.0     verify the release (tag without a leading v)
#   scripts/verify-images.sh edge       verify the images built from main
#   (latest, X.Y and X.Y.Z-rc.1 are accepted too)
#
# What it checks, per image (crucible-iap-api, crucible-iap-ui, crucible-iap-runner,
# crucible-agent): `cosign verify` and `cosign verify-attestation --type cyclonedx`,
# both pinned to the keyless identity of THIS repository's
# .github/workflows/ci.yml at the exact ref (refs/heads/main for edge, the release
# tag for a version) and to the GitHub Actions issuer. No other signer is accepted.
#
# Why cosign 2.6.3 is the minimum: images are signed with cosign 3, which stores
# the signature as a sigstore bundle. Clients older than 2.6.3 do not look there
# and print "no signatures found" for a signed image, which is indistinguishable
# from an unsigned one. The script refuses to run with an older client instead of
# reporting a wrong result.
#
# Installs still on the legacy (pre-organisation) path: signatures are published
# only on the org path, the digests are identical. Verify the digest you pulled
# with the org name, see docs/security.md ("Verifying images").
#
# Environment hooks:
#   COSIGN          cosign binary to use (default: cosign)
#   VERIFY_IMAGES   space-separated subset of the four images (used by the test)
set -euo pipefail

org="ghcr.io/forged-in-feathers-technology"
issuer="https://token.actions.githubusercontent.com"
all_images="crucible-iap-api crucible-iap-ui crucible-iap-runner crucible-agent"
min_cosign="2.6.3"
cosign="${COSIGN:-cosign}"

mode="tag"
if [[ "${1:-}" == "--digest" ]]; then
  mode="digest"
  shift
  if [ "$#" -ne 5 ]; then
    echo "usage: $0 --digest <edge|X.Y.Z[-prerelease]> API_REF UI_REF RUNNER_REF AGENT_REF" >&2
    exit 2
  fi
  ver="$1"
  shift
  case "$ver" in
    edge) ;;
    *)
      if ! [[ "$ver" =~ ^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]]; then
        echo "error: digest mode requires edge or a full X.Y.Z[-prerelease] version" >&2
        exit 2
      fi
      ;;
  esac
  refs=("$@")
  expected_images=(crucible-iap-api crucible-iap-ui crucible-iap-runner crucible-agent)
  for i in "${!expected_images[@]}"; do
    expected_prefix="$org/${expected_images[$i]}@sha256:"
    if [[ ! "${refs[$i]}" =~ ^${expected_prefix//./\\.}[0-9a-f]{64}$ ]]; then
      echo "error: digest reference $((i + 1)) must be ${expected_images[$i]}@sha256:<64 lowercase hex>" >&2
      exit 2
    fi
  done
else
  ver="${1:-}"
  if [ -z "$ver" ]; then
    echo "usage: $0 <version|edge> or --digest <edge|X.Y.Z[-prerelease]> API_REF UI_REF RUNNER_REF AGENT_REF" >&2
    exit 2
  fi
  case "$ver" in
    v*)
      echo "error: '$ver' starts with v; image tags carry no v prefix (use ${ver#v})" >&2
      exit 2
      ;;
  esac
  if ! [[ "$ver" =~ ^(edge|latest|[0-9]+\.[0-9]+(\.[0-9]+(-[0-9A-Za-z.-]+)?)?)$ ]]; then
    echo "error: '$ver' is not edge, latest, X.Y or X.Y.Z[-prerelease]" >&2
    exit 2
  fi
fi

# Anchored identity: this repo's ci.yml at the exact ref, never a prefix or org-wide match.
identity_prefix='^https://github\.com/Forged-in-Feathers-Technology/crucible-iap/\.github/workflows/ci\.yml@'
if [ "$ver" = edge ]; then
  identity="${identity_prefix}refs/heads/main\$"
elif [ "$mode" = digest ]; then
  identity="${identity_prefix}refs/tags/v${ver//./\\.}\$"
elif [ "$ver" = latest ] || [[ "$ver" =~ ^[0-9]+\.[0-9]+$ ]]; then
  # a moving tag: any release tag of this repository
  identity="${identity_prefix}refs/tags/v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?\$"
else
  identity="${identity_prefix}refs/tags/v${ver//./\\.}\$"
fi

# Client version gate.
if ! raw=$("$cosign" version 2>/dev/null); then
  echo "error: could not run '$cosign version'; install cosign $min_cosign or newer" >&2
  exit 2
fi
have=$(sed -n 's/^GitVersion:[[:space:]]*//p' <<<"$raw" | head -n1)
have="${have#v}"
if ! [[ "$have" =~ ^[0-9]+\.[0-9]+\.[0-9]+ ]]; then
  echo "error: could not parse the cosign version ('$have'); cosign $min_cosign or newer is required" >&2
  exit 2
fi
core="${have%%[-+]*}"
if [ "$(printf '%s\n%s\n' "$min_cosign" "$core" | sort -V | head -n1)" != "$min_cosign" ]; then
  echo "error: cosign $have is too old; cosign $min_cosign or newer is required (older clients report" >&2
  echo "       'no signatures found' for images signed with cosign 3)" >&2
  exit 2
fi

images="${VERIFY_IMAGES:-$all_images}"
if [ "$mode" = digest ]; then
  images="$all_images"
fi
for img in $images; do
  case " $all_images " in
    *" $img "*) ;;
    *)
      echo "error: unknown image '$img' (known: $all_images)" >&2
      exit 2
      ;;
  esac
done

first_error() {
  local line
  line=$(grep -m1 '^Error' <<<"$1" || true)
  [ -n "$line" ] || line=$(head -n1 <<<"$1")
  printf '%s' "$line"
}

fail=0
image_index=0
for img in $images; do
  if [ "$mode" = digest ]; then
    ref="${refs[$image_index]}"
    image_index=$((image_index + 1))
  else
    ref="$org/$img:$ver"
  fi
  if ! out=$("$cosign" verify \
    --certificate-identity-regexp "$identity" \
    --certificate-oidc-issuer "$issuer" \
    "$ref" 2>&1 >/dev/null); then
    echo "FAIL signature $ref: $(first_error "$out")" >&2
    fail=1
    continue
  fi
  if ! out=$("$cosign" verify-attestation --type cyclonedx \
    --certificate-identity-regexp "$identity" \
    --certificate-oidc-issuer "$issuer" \
    "$ref" 2>&1 >/dev/null); then
    echo "FAIL sbom $ref: $(first_error "$out")" >&2
    fail=1
    continue
  fi
  echo "OK   $ref"
done
exit "$fail"
