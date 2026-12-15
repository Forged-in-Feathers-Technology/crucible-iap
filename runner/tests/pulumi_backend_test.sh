#!/usr/bin/env bash
# Tests how runner/entrypoint.sh chooses the Pulumi state backend.
# Run from the repo root: bash runner/tests/pulumi_backend_test.sh
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
entry="${root}/runner/entrypoint.sh"

log()  { echo "[log] $*"; }
fail() { echo "[fail] $*"; exit 1; }
eval "$(sed -n '/^configure_pulumi_backend() {/,/^}/p' "${entry}")"
eval "$(sed -n '/^run_pulumi() {/,/^}/p' "${entry}")"
declare -F configure_pulumi_backend run_pulumi >/dev/null || { echo "FAIL: functions not found in entrypoint.sh"; exit 1; }

failures=0
check() {
    if eval "$2"; then echo "ok   $1"; else echo "FAIL $1"; failures=$((failures + 1)); fi
}

export CRUCIBLE_API_URL=http://api:8080/ CRUCIBLE_JOB_TOKEN=job-token

# configured <value|--unset>: print the environment the Pulumi CLI would get.
configured() {
    (
        export PULUMI_ACCESS_TOKEN=user-token PULUMI_SKIP_CHECKPOINTS=true PULUMI_API=http://elsewhere
        unset PULUMI_FALLBACK_TO_STATE_SECRETS_MANAGER
        if [[ "$1" == "--unset" ]]; then unset PULUMI_BACKEND_URL; else export PULUMI_BACKEND_URL="$1"; fi
        PULUMI_STATE_MODE=external
        configure_pulumi_backend
        printf 'mode=%s url=%s token=%s fallback=%s skip=%s api=%s\n' "${PULUMI_STATE_MODE}" \
            "${PULUMI_BACKEND_URL}" "${PULUMI_ACCESS_TOKEN}" "${PULUMI_FALLBACK_TO_STATE_SECRETS_MANAGER:-}" \
            "${PULUMI_SKIP_CHECKPOINTS:-}" "${PULUMI_API:-}"
    )
}
managed='mode=managed url=http://api:8080/api/v1/pulumi token=job-token fallback=true skip= api='
for value in --unset "" "   " $'\t\n '; do
    check "managed for $(printf '%q' "${value}")" '[[ "$(configured "${value}")" == "${managed}" ]]'
done
external='mode=external url=s3://bucket?region=x token=user-token fallback= skip=true api=http://elsewhere'
check "external backend keeps the stack's settings" '[[ "$(configured "s3://bucket?region=x")" == "${external}" ]]'

calls="$(mktemp)"
trap 'rm -f -- "$calls"' EXIT
curl() { :; }
upload_plan() { :; }
report_pulumi_summary() { :; }
report_status() { :; }
# A refused select and init must stop the run without trying another backend.
pulumi() {
    echo "$*" >> "$calls"
    [[ "$1" != stack ]]
}
export CRUCIBLE_STACK_ID=fixture CRUCIBLE_RUN_ID=fixture

# run <mode> <passphrase>
run() {
    : > "$calls"
    ( PULUMI_STATE_MODE="$1" PULUMI_CONFIG_PASSPHRASE="$2" PULUMI_BACKEND_URL=s3://secret-bucket
      CRUCIBLE_RUN_TYPE=tracked; run_pulumi ) 2>&1
}
rc=0; out="$(run managed "")" || rc=$?
check "passphrase is required" '[[ $rc -ne 0 && "$out" == *PULUMI_CONFIG_PASSPHRASE* && "$(cat "$calls")" == version ]]'
rc=0; out="$(run managed p)" || rc=$?
check "managed refusal stops the run" '[[ $rc -ne 0 ]] && ! grep -qE "^(preview|up|login)" "$calls"'
check "managed init uses the passphrase provider" 'grep -qx "stack init crucible-fixture --non-interactive --secrets-provider passphrase" "$calls"'
check "backend URL is not logged" '[[ "$out" != *secret-bucket* ]]'
rc=0; out="$(run external p)" || rc=$?
check "external init keeps its own secrets provider" 'grep -qx "stack init crucible-fixture --non-interactive" "$calls"'

# No object-store credential may return, and the backend is chosen before the clone.
check "entrypoint has no object-store variable" \
    '! grep -nE "CRUCIBLE_MINIO|AWS_ACCESS_KEY_ID|AWS_SECRET_ACCESS_KEY" "${entry}"'
call_line="$(grep -nE '^if \[\[ "\$\{CRUCIBLE_TOOL\}" == "pulumi" \]\]; then configure_pulumi_backend; fi$' "${entry}" | head -1 | cut -d: -f1)"
clone_line="$(grep -n 'git clone' "${entry}" | head -1 | cut -d: -f1)"
check "backend is configured before git clone" '[[ -n "${call_line}" && -n "${clone_line}" && "${call_line}" -lt "${clone_line}" ]]'

if [[ "${failures}" -ne 0 ]]; then
    echo "${failures} case(s) failed"
    exit 1
fi
echo "PASS"
