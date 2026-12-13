#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
#
# Negative and positive tests for scripts/verify-images.sh, run against the real
# registry. Runs in CI before every real verification so a verifier that has
# stopped detecting unsigned images cannot pass silently.
#
# Fixtures (immutable release tags on ghcr.io/forged-in-feathers-technology):
#   crucible-iap-api:0.9.11     never signed -> verification must FAIL
#   crucible-iap-runner:0.9.11  signed and SBOM-attested -> verification must PASS
#                               (positive control: the detector does not fail everything)
#
# COSIGN selects the cosign binary (default: cosign).
set -uo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
script="$here/verify-images.sh"
export COSIGN="${COSIGN:-cosign}"
org="ghcr.io/forged-in-feathers-technology"

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

failures=0
pass() { echo "PASS $1"; }
fail() { echo "FAIL $1"; failures=$((failures + 1)); }

# run <env assignments...> -- <args...>: sets rc and out (stdout and stderr merged)
run() {
  local envs=()
  while [ "$1" != "--" ]; do envs+=("$1"); shift; done
  shift
  out=$(env ${envs[@]+"${envs[@]}"} bash "$script" "$@" 2>&1)
  rc=$?
}
show() { printf '%s\n' "$out" | sed 's/^/    /'; }

# 1. no argument
run -- ; show
if [ "$rc" -ne 0 ]; then pass "no argument is refused"; else fail "no argument is refused"; fi

# 2. leading v
run -- v0.9.11; show
if [ "$rc" -ne 0 ] && printf '%s' "$out" | grep -q 'no v prefix'; then
  pass "leading v is refused"
else
  fail "leading v is refused"
fi

# 3. old cosign is refused and never asked to verify
mkdir -p "$work/fake"
cat >"$work/fake/cosign" <<EOF
#!/usr/bin/env bash
if [ "\$1" = version ]; then
  echo "GitVersion:    v2.6.2"
  exit 0
fi
echo "\$@" >>"$work/fake/calls"
exit 0
EOF
chmod +x "$work/fake/cosign"
run COSIGN="$work/fake/cosign" -- 0.9.11; show
if [ "$rc" -ne 0 ] && printf '%s' "$out" | grep -q '2\.6\.3' && [ ! -e "$work/fake/calls" ]; then
  pass "cosign older than 2.6.3 is refused and never asked to verify"
else
  fail "cosign older than 2.6.3 is refused and never asked to verify"
fi

# 4. the unsigned fixture must fail (D-10)
run VERIFY_IMAGES=crucible-iap-api -- 0.9.11; show
if [ "$rc" -ne 0 ] && printf '%s' "$out" | grep -q "FAIL signature $org/crucible-iap-api:0.9.11"; then
  pass "unsigned crucible-iap-api:0.9.11 fails verification"
else
  fail "unsigned crucible-iap-api:0.9.11 fails verification"
fi

# 5. positive control: the signed fixture must pass
run VERIFY_IMAGES=crucible-iap-runner -- 0.9.11; show
if [ "$rc" -eq 0 ] && printf '%s' "$out" | grep -q "^OK   $org/crucible-iap-runner:0.9.11"; then
  pass "signed crucible-iap-runner:0.9.11 passes verification"
else
  fail "signed crucible-iap-runner:0.9.11 passes verification"
fi

# 6. an image outside the fixed four
run VERIFY_IMAGES=bogus -- 0.9.11; show
if [ "$rc" -ne 0 ]; then pass "unknown image name is refused"; else fail "unknown image name is refused"; fi

if [ "$failures" -ne 0 ]; then
  echo "test-verify-images: $failures failure(s)"
  exit 1
fi
echo "test-verify-images: OK"
