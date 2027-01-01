#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
# Tests record_planned_commit in runner/entrypoint.sh. Run from the repo root:
#   bash runner/tests/record_commit_test.sh
set -euo pipefail
entry="$(dirname "${BASH_SOURCE[0]}")/../entrypoint.sh"
eval "$(sed -n '/^record_planned_commit() {/,/^}/p' "$entry")"

log() { :; }
fail() { echo "$*" >&2; exit 1; }
git() { echo abc123; }
curl() { echo x >> "$calls"; echo -n "$http"; }
calls="$(mktemp)"
trap 'rm -f -- "$calls"' EXIT
API_HEADERS=()
CRUCIBLE_API_URL=http://localhost CRUCIBLE_RUN_ID=r CRUCIBLE_TOOL=opentofu

for http in 204 404; do CRUCIBLE_RUN_TYPE=tracked record_planned_commit .; done
for http in 000 401 500; do
    if (CRUCIBLE_RUN_TYPE=tracked record_planned_commit .) 2>/dev/null; then echo "FAIL: continued after $http"; exit 1; fi
done
# An older server would apply, not destroy, when this preview is confirmed.
if (http=404 CRUCIBLE_TOOL=terragrunt CRUCIBLE_RUN_TYPE=destroy record_planned_commit .) 2>/dev/null; then
    echo "FAIL: terragrunt destroy continued against an older server"; exit 1
fi
: > "$calls"
for t in apply apply-destroy; do CRUCIBLE_RUN_TYPE=$t record_planned_commit .; done
[[ ! -s "$calls" ]] || { echo "FAIL: apply phase reported a commit"; exit 1; }
echo 'PASS planned commit is recorded before planning, never at apply'
