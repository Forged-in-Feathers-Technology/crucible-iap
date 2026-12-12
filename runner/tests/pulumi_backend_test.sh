#!/usr/bin/env bash
# Tests require_pulumi_backend() from runner/entrypoint.sh (SEC-03, D-01).
# Run from the repo root: bash runner/tests/pulumi_backend_test.sh
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
entry="${root}/runner/entrypoint.sh"

# Load only the function under test, with stub log/fail.
log()  { echo "[log] $*"; }
fail() { echo "[fail] $*"; exit 1; }
eval "$(sed -n '/^require_pulumi_backend() {/,/^}/p' "${entry}")"
declare -F require_pulumi_backend >/dev/null || { echo "FAIL: require_pulumi_backend not found in entrypoint.sh"; exit 1; }

failures=0
# assert_case <name> <got-exit> <want-exit> <want-output-substring> <output>
assert_case() {
    local name="$1" rc="$2" want_rc="$3" want_out="$4" out="$5"
    if [[ "${rc}" -ne "${want_rc}" ]]; then
        echo "FAIL ${name}: exit ${rc}, want ${want_rc}: ${out}"
        failures=$((failures + 1))
    elif [[ "${out}" != *"${want_out}"* ]]; then
        echo "FAIL ${name}: output lacks '${want_out}': ${out}"
        failures=$((failures + 1))
    else
        echo "ok   ${name}"
    fi
}

# run_case <name> <set|unset> <value> <want-exit> <want-output-substring>
run_case() {
    local name="$1" mode="$2" value="$3" want_rc="$4" want_out="$5" out rc=0
    out="$(
        if [[ "${mode}" == "set" ]]; then export PULUMI_BACKEND_URL="${value}"; else unset PULUMI_BACKEND_URL; fi
        require_pulumi_backend 2>&1
    )" || rc=$?
    assert_case "${name}" "${rc}" "${want_rc}" "${want_out}" "${out}"
    LAST_OUT="${out}"
}

run_case "unset fails"            unset ""                         1 "PULUMI_BACKEND_URL is not set"
run_case "unset links the guide"  unset ""                         1 "operator-guide.md#move-pulumi-state-out-of-minio"
lines="$(printf '%s\n' "${LAST_OUT}" | wc -l)"
[[ "${lines}" -eq 1 ]] || { echo "FAIL message is ${lines} lines, want 1"; failures=$((failures + 1)); }
run_case "empty fails"            set   ""                         1 "PULUMI_BACKEND_URL is not set"
run_case "whitespace fails"       set   "   "                      1 "PULUMI_BACKEND_URL is not set"
run_case "tab and newline fail"   set   $'\t\n '                   1 "PULUMI_BACKEND_URL is not set"
run_case "s3 url passes"          set   "s3://bucket?region=x"     0 ""
run_case "https url passes"       set   "https://api.pulumi.com"   0 ""

# File-level guards: no object-store variable or AWS key export, and the check
# runs before the first git clone.
if grep -nE 'CRUCIBLE_MINIO|AWS_ACCESS_KEY_ID|AWS_SECRET_ACCESS_KEY' "${entry}"; then
    echo "FAIL entrypoint still references object-store credentials"
    failures=$((failures + 1))
else
    echo "ok   entrypoint has no object-store variable"
fi
call_line="$(grep -nE '^if \[\[ "\$\{CRUCIBLE_TOOL\}" == "pulumi" \]\]; then require_pulumi_backend; fi$' "${entry}" | head -1 | cut -d: -f1)"
clone_line="$(grep -n 'git clone' "${entry}" | head -1 | cut -d: -f1)"
if [[ -n "${call_line}" && -n "${clone_line}" && "${call_line}" -lt "${clone_line}" ]]; then
    echo "ok   require_pulumi_backend is called before git clone"
else
    echo "FAIL require_pulumi_backend call (line '${call_line}') is not before git clone (line '${clone_line}')"
    failures=$((failures + 1))
fi

if [[ "${failures}" -ne 0 ]]; then
    echo "${failures} case(s) failed"
    exit 1
fi
echo "PASS"
