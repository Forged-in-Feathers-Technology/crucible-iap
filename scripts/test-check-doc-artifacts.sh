#!/usr/bin/env bash
set -euo pipefail

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

cat > "$tmp/docker" <<'SH'
#!/usr/bin/env bash
printf '%s\n' "$*" >> "$ARTIFACT_CHECK_LOG"
[[ ${FAIL_DOCKER:-false} != true ]]
SH
cat > "$tmp/curl" <<'SH'
#!/usr/bin/env bash
printf '%s\n' "$*" >> "$ARTIFACT_CHECK_LOG"
[[ ${FAIL_CURL:-false} != true ]]
SH
chmod +x "$tmp/docker" "$tmp/curl"
export ARTIFACT_CHECK_LOG="$tmp/calls.log"
export PATH="$tmp:$PATH"

list=$("$root/scripts/check-doc-artifacts.sh" --list v0.10.0)
grep -Fq 'ghcr.io/forged-in-feathers-technology/crucible-iap-api:0.10.0' <<<"$list"
grep -Fq 'ghcr.io/forged-in-feathers-technology/crucible-iap-ui:latest' <<<"$list"
grep -Fq '/releases/download/v0.10.0/crucible_linux_amd64' <<<"$list"
grep -Fq '/releases/download/v0.10.0/checksums.txt.sigstore.json' <<<"$list"
grep -Fq '/releases/download/v0.10.0/crucible_darwin_arm64' <<<"$list"
grep -Fq '/releases/latest/download/crucible_linux_amd64' <<<"$list"

: > "$ARTIFACT_CHECK_LOG"
"$root/scripts/check-doc-artifacts.sh" v0.10.0 >/dev/null
grep -Fq 'manifest inspect ghcr.io/forged-in-feathers-technology/crucible-iap-api:0.10.0' "$ARTIFACT_CHECK_LOG"
grep -Fq 'https://github.com/Forged-in-Feathers-Technology/crucible-iap/releases/download/v0.10.0/crucible_linux_amd64' "$ARTIFACT_CHECK_LOG"

if FAIL_DOCKER=true "$root/scripts/check-doc-artifacts.sh" v0.10.0 >/dev/null 2>&1; then
  echo 'expected image resolution failure to fail the checker' >&2
  exit 1
fi
if FAIL_CURL=true "$root/scripts/check-doc-artifacts.sh" v0.10.0 >/dev/null 2>&1; then
  echo 'expected download resolution failure to fail the checker' >&2
  exit 1
fi
if "$root/scripts/check-doc-artifacts.sh" not-a-tag >/dev/null 2>&1; then
  echo 'expected invalid release tag to be rejected' >&2
  exit 1
fi
mkdir -p "$tmp/release/dist" "$tmp/release/sboms"
for asset in crucible_linux_amd64 crucible_linux_arm64 crucible_darwin_amd64 crucible_darwin_arm64 checksums.txt checksums.txt.sigstore.json; do
  touch "$tmp/release/dist/$asset"
done
for asset in crucible-iap-api-sbom.cdx.json crucible-iap-ui-sbom.cdx.json crucible-iap-runner-sbom.cdx.json crucible-agent-sbom.cdx.json; do
  touch "$tmp/release/sboms/$asset"
done
(cd "$tmp/release" && "$root/scripts/check-doc-artifacts.sh" --pre-release v0.10.0 >/dev/null)
rm "$tmp/release/dist/crucible_linux_amd64"
if (cd "$tmp/release" && "$root/scripts/check-doc-artifacts.sh" --pre-release v0.10.0 >/dev/null 2>&1); then
  echo 'expected missing release asset to fail the pre-release checker' >&2
  exit 1
fi
echo 'documentation artifact checker tests passed'
