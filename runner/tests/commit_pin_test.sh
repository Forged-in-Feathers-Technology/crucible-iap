#!/usr/bin/env bash
# Tests checkout_pinned_commit in runner/entrypoint.sh against a local repository.
# Run from the repo root: bash runner/tests/commit_pin_test.sh
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
work="$(mktemp -d)"
trap 'rm -rf "${work}"' EXIT

log()  { echo "[log] $*" >&2; }
fail() { echo "[fail] $*" >&2; exit 1; }
eval "$(sed -n '/^checkout_pinned_commit() {/,/^}/p' "${root}/runner/entrypoint.sh")"
declare -F checkout_pinned_commit >/dev/null || { echo "FAIL: function not found"; exit 1; }

export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1
git init -q -b main "${work}/origin"
g() { git -C "${work}/origin" -c user.name=t -c user.email=t@example.invalid "$@"; }
g commit -q --allow-empty -m one
one="$(g rev-parse HEAD)"
g commit -q --allow-empty -m two
two="$(g rev-parse HEAD)"

clone() { rm -rf "${work}/repo"; git clone -q --depth=1 "file://${work}/origin" "${work}/repo"; }
head_of() { git -C "${work}/repo" rev-parse HEAD; }

clone; CRUCIBLE_COMMIT_SHA="" checkout_pinned_commit "${work}/repo"
[[ "$(head_of)" == "${two}" ]] || { echo "FAIL: unpinned run moved"; exit 1; }

clone; CRUCIBLE_COMMIT_SHA="${two:0:12}" checkout_pinned_commit "${work}/repo"
[[ "$(head_of)" == "${two}" ]] || { echo "FAIL: short id at branch head"; exit 1; }

clone; CRUCIBLE_COMMIT_SHA="${one}" checkout_pinned_commit "${work}/repo"
[[ "$(head_of)" == "${one}" ]] || { echo "FAIL: approved commit not checked out after branch moved"; exit 1; }

for bad in "$(printf 'f%.0s' {1..40})" 'main' '--upload-pack=x'; do
    clone
    if (CRUCIBLE_COMMIT_SHA="${bad}" checkout_pinned_commit "${work}/repo") 2>/dev/null; then
        echo "FAIL: accepted ${bad}"; exit 1
    fi
done
echo "PASS: commit pinning"
