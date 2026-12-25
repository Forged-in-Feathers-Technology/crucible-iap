#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
set -euo pipefail
entry="$(dirname "${BASH_SOURCE[0]}")/../entrypoint.sh"
work="$(mktemp -d)"
trap 'rm -rf -- "$work"' EXIT
# Match the established function extraction convention; no runner environment needed.
sed -n '/^supervise() {/,/^}/p' "$entry" > "$work/supervise.sh"
if ! grep -q '^supervise() {' "$work/supervise.sh"; then
    echo 'FAIL supervisor missing: SIGTERM cannot reach infrastructure tool' >&2
    exit 1
fi
cat > "$work/job.sh" <<'JOB'
#!/usr/bin/env bash
set -euo pipefail
log() { echo "$*" >&2; }
fail() { log "$*"; exit 1; }
source "$1/supervise.sh"
work="$1"
job() {
    case "$2" in
        success) true ;;
        error) exit 3 ;;
        fail) fail 'intentional failure' ;;
        errexit) echo first > "$work/steps"; false; echo third >> "$work/steps" ;;
        signal) "$work/engine.sh" "$work"; echo later > "$work/later" ;;
        conditional) "$work/engine.sh" "$work" || log 'engine error'; echo later > "$work/later" ;;
    esac
}
supervise job "$@"
JOB
cat > "$work/engine.sh" <<'ENGINE'
#!/usr/bin/env bash
set -euo pipefail
work="$1"
trap 'echo INT >> "$work/signals"; rm -f "$work/lock"; sleep 1; exit 0' INT
: > "$work/lock"
: > "$work/ready"
while :; do sleep .1; done
ENGINE
chmod +x "$work/job.sh" "$work/engine.sh"
expect_status() {
    local mode="$1" expected="$2" status=0
    "$work/job.sh" "$work" "$mode" || status=$?
    [[ "$status" == "$expected" ]] || { echo "FAIL $mode exit=$status expected=$expected" >&2; exit 1; }
}
expect_status success 0
expect_status error 3
expect_status fail 1
expect_status errexit 1
! grep -q third "$work/steps"
for mode in signal conditional; do
    rm -f "$work/ready" "$work/signals" "$work/later"
    # Emulate an independently launched PID 1, without Bash async SIGINT-ignore inheritance.
    set -m
    "$work/job.sh" "$work" "$mode" & pid=$!
    set +m
    ready=false
    for _ in {1..100}; do
        if [[ -f "$work/ready" ]]; then ready=true; break; fi
        sleep .02
    done
    [[ "$ready" == true ]] || { kill "$pid"; echo 'FAIL engine did not start' >&2; exit 1; }
    kill -TERM "$pid"
    sleep .2
    kill -TERM "$pid" 2>/dev/null || true
    finished=false
    for _ in {1..100}; do
        if ! kill -0 "$pid" 2>/dev/null; then finished=true; break; fi
        sleep .04
    done
    if [[ "$finished" == false ]]; then kill -KILL "$pid"; echo 'FAIL cancellation exceeded 5s' >&2; exit 1; fi
    status=0; wait "$pid" || status=$?
    [[ "$status" == 143 ]] || { echo "FAIL cancel exit=$status" >&2; exit 1; }
    [[ ! -f "$work/lock" && ! -f "$work/later" ]]
    [[ "$(wc -l < "$work/signals")" == 1 ]]
done
echo 'PASS supervisor preserves failures, forwards one interrupt, unlocks and runs no later step'
