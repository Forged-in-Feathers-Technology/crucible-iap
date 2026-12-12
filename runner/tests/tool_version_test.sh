#!/usr/bin/env bash
# Tests validate_tool_version() from runner/entrypoint.sh and keeps its pattern
# identical to api/internal/toolversion (SEC-06).
# Run from the repo root: bash runner/tests/tool_version_test.sh
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
entry="${root}/runner/entrypoint.sh"
gofile="${root}/api/internal/toolversion/toolversion.go"
work="$(mktemp -d)"
trap 'rm -rf "${work}"' EXIT

# Load only the pattern assignment and the function under test, with stub log/fail.
log()  { echo "[log] $*"; }
fail() { echo "[fail] $*"; exit 1; }
eval "$(grep -E '^TOOL_VERSION_RE=' "${entry}")"
eval "$(sed -n '/^validate_tool_version() {/,/^}/p' "${entry}")"
[[ -n "${TOOL_VERSION_RE:-}" ]] || { echo "FAIL: TOOL_VERSION_RE not found in entrypoint.sh"; exit 1; }
declare -F validate_tool_version >/dev/null || { echo "FAIL: validate_tool_version not found in entrypoint.sh"; exit 1; }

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

# run_case <name> <version> <want-exit> <want-output-substring>
run_case() {
    local name="$1" ver="$2" want_rc="$3" want_out="$4" out rc=0
    out="$(CRUCIBLE_TOOL_VERSION="${ver}" validate_tool_version 2>&1)" || rc=$?
    assert_case "${name}" "${rc}" "${want_rc}" "${want_out}" "${out}"
}

run_case "empty means baked"     ""           0 ""
run_case "plain version"         "1.9.0"      0 ""
run_case "pre-release"           "1.10.0-rc1" 0 ""
run_case "v prefix"              "v1.9.0"     1 "invalid tool_version"
run_case "latest"                "latest"     1 "invalid tool_version"
run_case "two parts"             "1.9"        1 "invalid tool_version"
run_case "build metadata"        "1.9.0+b1"   1 "invalid tool_version"
run_case "range"                 "~>1.9"      1 "invalid tool_version"
run_case "empty pre-release"     "1.9.0-"     1 "invalid tool_version"
run_case "double dot"            "1.9.0-rc..1" 1 "invalid tool_version"
run_case "leading space"         " 1.9.0"     1 "invalid tool_version"
run_case "trailing space"        "1.9.0 "     1 "invalid tool_version"
run_case "whitespace only"       "   "        1 "invalid tool_version"
run_case "shell chars"           "1.9.0 ; id" 1 "invalid tool_version '1.9.0 ; id'"
run_case "control chars masked"  $'1.9.0\x01\x7f' 1 "invalid tool_version '1.9.0??'"
run_case "letter suffix"         "1.9.0x"     1 "invalid tool_version"
run_case "fullwidth digits"      "１.９.０"   1 "invalid tool_version"
run_case "trailing newline"      $'1.9.0\n'   1 "invalid tool_version"
run_case "65 bytes"              "1.9.0-$(printf 'a%.0s' $(seq 1 59))" 1 "invalid tool_version"
run_case "64 bytes"              "1.9.0-$(printf 'a%.0s' $(seq 1 58))" 0 ""

# A newline in the value must still produce exactly one output line.
out="$(CRUCIBLE_TOOL_VERSION=$'1.9.0\n; id' validate_tool_version 2>&1)" || true
if [[ "$(printf '%s\n' "${out}" | wc -l)" -eq 1 ]]; then echo "ok   newline value prints one line"; else
    echo "FAIL newline value prints ${out}"; failures=$((failures + 1)); fi

# A command substitution in the value is never executed.
out="$(CRUCIBLE_TOOL_VERSION="1.9.0\$(touch ${work}/pwned)" validate_tool_version 2>&1)" && rc=0 || rc=$?
assert_case "command substitution rejected" "${rc}" 1 "invalid tool_version" "${out}"
if [[ -e "${work}/pwned" ]]; then echo "FAIL injection marker was created"; failures=$((failures + 1)); else echo "ok   injection marker absent"; fi

# Drift guard: the Go and bash patterns must be byte-identical.
go_pattern="$(grep -E '^const Pattern = `' "${gofile}" | sed -E 's/^const Pattern = `(.*)`.*$/\1/')"
if [[ -z "${go_pattern}" ]]; then
    echo "FAIL could not extract Pattern from toolversion.go"; failures=$((failures + 1))
elif [[ "${go_pattern}" != "${TOOL_VERSION_RE}" ]]; then
    echo "FAIL pattern drift: go='${go_pattern}' bash='${TOOL_VERSION_RE}'"; failures=$((failures + 1))
else
    echo "ok   go and bash patterns identical"
fi

if [[ "${failures}" -ne 0 ]]; then
    echo "FAIL: ${failures} case(s) failed"
    exit 1
fi
echo PASS
