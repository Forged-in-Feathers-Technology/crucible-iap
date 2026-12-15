#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
set -euo pipefail
entry="$(dirname "${BASH_SOURCE[0]}")/../entrypoint.sh"
eval "$(sed -n '/^run_pulumi() {/,/^}/p' "$entry")"

log() { :; }
fail() { echo "$*" >&2; exit 1; }
curl() { :; }
upload_plan() { :; }
report_pulumi_summary() { :; }
report_status() {
    if [[ "${1}" == applying && "${2:-false}" == true && "${status_available}" == false ]]; then
        return 1
    fi
}
pulumi() {
    echo "$*" >> "$calls"
    if [[ "$1 $2" == "stack select" && "${stack_exists}" == false ]]; then
        return 1
    fi
}

calls="$(mktemp)"
PULUMI_STATE_MODE=external
trap 'rm -f -- "$calls"' EXIT
export PULUMI_CONFIG_PASSPHRASE=fixture PULUMI_BACKEND_URL=file:///fixture
export CRUCIBLE_STACK_ID=fixture CRUCIBLE_RUN_ID=fixture CRUCIBLE_API_URL=http://localhost CRUCIBLE_JOB_TOKEN=fixture
stack_exists=true
status_available=true

CRUCIBLE_RUN_TYPE=apply-destroy run_pulumi
grep -qx 'destroy --yes --non-interactive --stack crucible-fixture' "$calls"
if grep -q '^up ' "$calls"; then exit 1; fi
: > "$calls"
CRUCIBLE_RUN_TYPE=apply run_pulumi
grep -qx 'up --yes --non-interactive --stack crucible-fixture' "$calls"
if grep -q '^destroy ' "$calls"; then exit 1; fi

: > "$calls"
stack_exists=false
if (CRUCIBLE_RUN_TYPE=apply-destroy run_pulumi); then exit 1; fi
if grep -qE '^(stack init|destroy|up) ' "$calls"; then exit 1; fi

: > "$calls"
stack_exists=true
status_available=false
if (CRUCIBLE_RUN_TYPE=apply-destroy run_pulumi); then exit 1; fi
if grep -qE '^(destroy|up) ' "$calls"; then exit 1; fi
echo 'PASS Pulumi apply and confirmed destroy stay distinct and destroy fails closed'
