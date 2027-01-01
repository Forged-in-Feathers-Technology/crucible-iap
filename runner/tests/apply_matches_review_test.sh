#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
# A run must not change anything before confirmation, and a confirmed run must
# do what was previewed. Run from the repo root:
#   bash runner/tests/apply_matches_review_test.sh
set -euo pipefail
entry="$(dirname "${BASH_SOURCE[0]}")/../entrypoint.sh"
for fn in run_terragrunt run_ansible; do
    eval "$(sed -n "/^${fn}() {/,/^}/p" "$entry")"
done

work="$(mktemp -d)"
trap 'rm -rf -- "$work"' EXIT
calls="$work/calls"
log() { :; }
fail() { echo "$*" >&2; exit 1; }
curl() { :; }
run_hook() { :; }
report_status() { :; }
upload_plan() { :; }
report_ansible_summary() { :; }
check_state_backend() { :; }
tg_stub() { echo "$*" >> "$calls"; }
resolve_terragrunt_bin() { echo tg_stub; }
ansible() { echo stub; }
ansible-playbook() { echo "$1 ${2:-}" >> "$calls"; }
tee() { cat >/dev/null; }

export CRUCIBLE_STACK_ID=s CRUCIBLE_RUN_ID=r CRUCIBLE_API_URL=http://localhost CRUCIBLE_JOB_TOKEN=t
export CRUCIBLE_ANSIBLE_DESTROY_PLAYBOOK=teardown.yml

check() { # tool run_type must_match must_not_match
    : > "$calls"
    CRUCIBLE_RUN_TYPE="$2" "run_$1" >/dev/null
    grep -q -- "$3" "$calls" || { echo "FAIL $1 $2: expected '$3', got: $(cat "$calls")"; exit 1; }
    if grep -q -- "$4" "$calls"; then echo "FAIL $1 $2: must not run '$4'"; exit 1; fi
}

check terragrunt destroy       '^run-all plan -destroy' '^run-all destroy\|auto-approve'
check terragrunt apply-destroy '^run-all destroy'       '^run-all apply'
check terragrunt apply         '^run-all apply'         '^run-all destroy'
check ansible    destroy       '^teardown.yml --check'  '^site.yml'
check ansible    apply-destroy '^teardown.yml'          '^site.yml\|--check'
check ansible    apply         '^site.yml'              '^teardown.yml'
echo 'PASS previews change nothing and confirmed runs do what was previewed'
