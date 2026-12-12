#!/usr/bin/env bash
# Tests the tool download verification in runner/entrypoint.sh (SEC-05): the
# baked-version lookup, verify_download, download_verified and the OpenTofu,
# Terraform and Terragrunt resolvers, with curl replaced by a stub. No network.
# Run from the repo root: bash runner/tests/tool_verify_test.sh
# Needs bash, python3, sha256sum, unzip and awk.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
entry="${root}/runner/entrypoint.sh"
dockerfile="${root}/runner/Dockerfile"
work="$(mktemp -d)"
trap 'rm -rf "${work}"' EXIT

# Load only the functions under test, with stub log/fail (stderr, like the real ones).
log()  { echo "[log] $*" >&2; }
fail() { echo "[fail] $*" >&2; exit 1; }
for fn in baked_lookup baked_version tool_remedy verify_download download_verified \
          fetch_zip_tool resolve_opentofu_bin resolve_terraform_bin resolve_terragrunt_bin \
          run_opentofu run_terraform; do
    eval "$(sed -n "/^${fn}() {/,/^}/p" "${entry}")"
    declare -F "${fn}" >/dev/null || { echo "FAIL: ${fn} not found in entrypoint.sh"; exit 1; }
done

# The entrypoint assigns both unconditionally; the test points them at fixtures.
grep -qE '^BAKED_VERSIONS_FILE=/usr/local/share/crucible/baked-versions$' "${entry}" \
    || { echo "FAIL: BAKED_VERSIONS_FILE is not assigned unconditionally in entrypoint.sh"; exit 1; }
grep -qE '^VERSIONED_DIR=/tmp/versioned$' "${entry}" \
    || { echo "FAIL: VERSIONED_DIR is not assigned unconditionally in entrypoint.sh"; exit 1; }

BAKED_VERSIONS_FILE="${work}/baked-versions"
VERSIONED_DIR="${work}/versioned"
printf '%s\n' opentofu=1.9.0 terraform=1.10.5 terragrunt=0.72.1 > "${BAKED_VERSIONS_FILE}"
calls="${work}/calls"
ran="${work}/ran"

# ── Fixtures ─────────────────────────────────────────────────────────────────
fx="${work}/fx"
mkdir -p "${fx}"
python3 -I - "${fx}" <<'PY'
import sys, zipfile
d = sys.argv[1]
def mk(name, member, body):
    with zipfile.ZipFile(f"{d}/{name}", "w") as z:
        z.writestr(member, body)
mk("tofu-1.8.8.zip", "tofu", "#!/bin/sh\necho 'OpenTofu v1.8.8'\n")
mk("tofu-1.8.8-tampered.zip", "tofu", "#!/bin/sh\necho 'evil'\n")
mk("tofu-1.9.1.zip", "tofu", "#!/bin/sh\necho 'OpenTofu v1.9.1'\n")
mk("terraform-1.9.8.zip", "terraform", "#!/bin/sh\necho 'Terraform v1.9.8'\n")
open(f"{d}/terragrunt-0.68.0", "w").write("#!/bin/sh\necho 'terragrunt version v0.68.0'\n")
open(f"{d}/empty", "w").write("")
PY
sha() { sha256sum "$1" | awk '{print $1}'; }

arch="$(uname -m | sed 's/x86_64/amd64/;s/aarch64/arm64/')"
tofu_zip_name() { echo "tofu_$1_linux_${arch}.zip"; }
tofu_url()  { echo "https://github.com/opentofu/opentofu/releases/download/v$1/$(tofu_zip_name "$1")"; }
tofu_sums() { echo "https://github.com/opentofu/opentofu/releases/download/v$1/tofu_$1_SHA256SUMS"; }
tf_name()   { echo "terraform_$1_linux_${arch}.zip"; }
tf_url()    { echo "https://releases.hashicorp.com/terraform/$1/$(tf_name "$1")"; }
tf_sums()   { echo "https://releases.hashicorp.com/terraform/$1/terraform_$1_SHA256SUMS"; }
tg_name()   { echo "terragrunt_linux_${arch}"; }
tg_url()    { echo "https://github.com/gruntwork-io/terragrunt/releases/download/v$1/$(tg_name "$1")"; }
tg_sums()   { echo "https://github.com/gruntwork-io/terragrunt/releases/download/v$1/SHA256SUMS"; }

# ── curl stub: records every URL, answers from a route table ─────────────────
declare -A CODE=() FILE=() RC=()
route() {   # route <url> <http-code> [fixture-file] [curl-exit-code]
    CODE["$1"]="$2"; FILE["$1"]="${3:-}"; RC["$1"]="${4:-0}"
}
curl() {
    local out="" wflag=0 url=""
    while (( $# )); do
        case "$1" in
            -o) out="$2"; shift 2 ;;
            -w) wflag=1; shift 2 ;;
            --connect-timeout|--max-time|--max-filesize|--proto|--proto-redir|--max-redirs) shift 2 ;;
            -*) shift ;;
            *) url="$1"; shift ;;
        esac
    done
    echo "${url}" >> "${calls}"
    local code="${CODE[${url}]:-404}" rc="${RC[${url}]:-0}"
    if (( rc != 0 )); then
        if (( wflag )); then printf '000'; fi
        return "${rc}"
    fi
    if [[ "${code}" == 200 ]]; then cp "${FILE[${url}]}" "${out}"; fi
    if (( wflag )); then printf '%s' "${code}"; return 0; fi
    if [[ "${code}" == 200 ]]; then return 0; fi
    return 22
}

reset() { rm -rf "${VERSIONED_DIR}" "${ran}"; : > "${calls}"; CODE=(); FILE=(); RC=(); }
ncalls() { wc -l < "${calls}" | tr -d ' '; }

# A sums file with the given lines, written to a fixture path.
sums_file() { local f="${fx}/sums-$RANDOM"; printf '%b' "$1" > "${f}"; echo "${f}"; }

failures=0
check() {   # check <name> <ok:0|1> <detail>
    if [[ "$2" -eq 0 ]]; then echo "ok   $1"; else echo "FAIL $1: $3"; failures=$((failures + 1)); fi
}

# expect <name> <want-exit> <want-substr> <ver> <function>: run in a subshell
# and capture stdout+stderr.
LAST_OUT=""
expect() {
    local name="$1" want_rc="$2" want_out="$3" ver="$4" fn="$5" out rc=0
    out="$( (export CRUCIBLE_TOOL_VERSION="${ver}"; "${fn}") 2>&1 )" || rc=$?
    LAST_OUT="${out}"
    if [[ "${rc}" -ne "${want_rc}" ]]; then
        check "${name}" 1 "exit ${rc}, want ${want_rc}: ${out}"
    elif [[ "${out}" != *"${want_out}"* ]]; then
        check "${name}" 1 "output lacks '${want_out}': ${out}"
    else
        check "${name}" 0 ""
    fi
}

remedy_text="clear this stack's tool_version"
# expect_fail <name> <want-substr> <ver> <function>: a failure line must also end with the remedy.
expect_fail() {
    expect "$1" 1 "$2" "$3" "$4"
    [[ "${LAST_OUT}" == *"${remedy_text}"* ]]; check "$1 (remedy)" "$?" "no remedy: ${LAST_OUT}"
}
empty_dir() { [[ -z "$(ls -A "${VERSIONED_DIR}" 2>/dev/null)" ]]; }

# set_tofu <ver> <zip-fixture> <sums-body-printf-format>
set_tofu() {
    route "$(tofu_url "$1")" 200 "${fx}/$2"
    route "$(tofu_sums "$1")" 200 "$(sums_file "$3")"
}
good_line() { printf '%s  %s\\n' "$(sha "${fx}/$1")" "$2"; }

# ── Pass cases ───────────────────────────────────────────────────────────────
v=1.8.8; zname="$(tofu_zip_name ${v})"
reset; set_tofu ${v} tofu-1.8.8.zip "$(good_line tofu-1.8.8.zip "${zname}")"
expect "good tofu 1.8.8 resolves" 0 "${VERSIONED_DIR}/tofu-1.8.8" ${v} resolve_opentofu_bin
p="$(export CRUCIBLE_TOOL_VERSION=${v}; resolve_opentofu_bin 2>/dev/null)"
[[ -x "${p}" && "$("${p}")" == *"v1.8.8"* ]]; check "resolved tofu runs and reports 1.8.8" "$?" "${p}"
sed -n 1p "${calls}" | grep -q "${zname}\$"; check "binary requested first" "$?" "$(cat "${calls}")"
sed -n 2p "${calls}" | grep -q "_SHA256SUMS\$"; check "sums requested second" "$?" "$(cat "${calls}")"

h="$(sha "${fx}/tofu-1.8.8.zip")"
reset; set_tofu ${v} tofu-1.8.8.zip "$(printf '%s  %s\\n' "${h^^}" "${zname}")"
expect "uppercase correct hash passes" 0 "tofu-1.8.8" ${v} resolve_opentofu_bin

reset; line="$(good_line tofu-1.8.8.zip "${zname}")"
set_tofu ${v} tofu-1.8.8.zip "${line}${line}"
expect "identical duplicate lines pass" 0 "tofu-1.8.8" ${v} resolve_opentofu_bin

reset; set_tofu ${v} tofu-1.8.8.zip "$(printf '%s  *%s\\n' "${h}" "${zname}")"
expect "binary-mode *name matches" 0 "tofu-1.8.8" ${v} resolve_opentofu_bin

reset; set_tofu ${v} tofu-1.8.8.zip "$(printf '%s  other.zip\\n' "$(printf 'a%.0s' $(seq 1 64))")$(good_line tofu-1.8.8.zip "${zname}")"
expect "match among unrelated lines" 0 "tofu-1.8.8" ${v} resolve_opentofu_bin

# ── Failure cases (each also proves the one-line remedy) ─────────────────────
reset; set_tofu ${v} tofu-1.8.8-tampered.zip "$(good_line tofu-1.8.8.zip "${zname}")"
expect_fail "tampered zip is a mismatch" "checksum mismatch for ${zname}" ${v} resolve_opentofu_bin
empty_dir; check "tampered zip leaves nothing in VERSIONED_DIR" "$?" "$(ls -A "${VERSIONED_DIR}")"

reset; set_tofu ${v} tofu-1.8.8.zip ""
expect_fail "empty sums body has no entry" "has no entry for ${zname}" ${v} resolve_opentofu_bin
empty_dir; check "empty sums leaves nothing" "$?" "$(ls -A "${VERSIONED_DIR}")"

reset; set_tofu ${v} tofu-1.8.8.zip "$(printf '%s  tofu_9.9.9_linux_amd64.zip\\n' "${h}")"
expect_fail "no line for the filename" "has no entry for ${zname}" ${v} resolve_opentofu_bin

reset; set_tofu ${v} tofu-1.8.8.zip "$(printf '%s  %s.sig\\n' "${h}" "${zname}")"
expect_fail "line only for a longer filename" "has no entry for ${zname}" ${v} resolve_opentofu_bin

reset; set_tofu ${v} tofu-1.8.8.zip "$(printf '%s  %s\\n' "${h:0:63}" "${zname}")"
expect_fail "63-char hash has no entry" "has no entry for ${zname}" ${v} resolve_opentofu_bin

reset; set_tofu ${v} tofu-1.8.8.zip "${line}$(printf '%s  %s\\n' "$(printf 'b%.0s' $(seq 1 64))" "${zname}")"
expect_fail "conflicting duplicate lines fail" "conflicting hashes for ${zname}" ${v} resolve_opentofu_bin

reset; route "$(tofu_url ${v})" 200 "${fx}/tofu-1.8.8.zip"; route "$(tofu_sums ${v})" 404
expect_fail "404 sums: not published" "no checksum file is published for opentofu v${v}" ${v} resolve_opentofu_bin
empty_dir; check "404 leaves nothing" "$?" "$(ls -A "${VERSIONED_DIR}")"

reset; route "$(tofu_url ${v})" 200 "${fx}/tofu-1.8.8.zip"; route "$(tofu_sums ${v})" 500
expect_fail "500 sums: could not be fetched" "could not be fetched (HTTP 500)" ${v} resolve_opentofu_bin

reset; route "$(tofu_url ${v})" 200 "${fx}/tofu-1.8.8.zip"; route "$(tofu_sums ${v})" 000 "" 6
expect_fail "curl network error on sums" "could not be fetched (HTTP 000)" ${v} resolve_opentofu_bin
empty_dir; check "network error leaves nothing" "$?" "$(ls -A "${VERSIONED_DIR}")"

reset; route "$(tofu_url ${v})" 404; route "$(tofu_sums ${v})" 200 "$(sums_file "${line}")"
expect_fail "binary download failure" "failed to download opentofu v${v}" ${v} resolve_opentofu_bin
! grep -q "_SHA256SUMS" "${calls}"; check "sums never requested after a failed binary download" "$?" "$(cat "${calls}")"

# ── Baked fast path and adjacency ────────────────────────────────────────────
reset
expect "requested 1.9.0 (baked) returns tofu" 0 "tofu" 1.9.0 resolve_opentofu_bin
[[ "$(ncalls)" -eq 0 ]]; check "baked version makes no curl call" "$?" "$(cat "${calls}")"
[[ "$( (export CRUCIBLE_TOOL_VERSION=1.9.0; resolve_opentofu_bin 2>/dev/null) )" == "tofu" ]]; check "baked version prints exactly tofu" "$?" ""
reset
expect "empty version returns tofu" 0 "tofu" "" resolve_opentofu_bin
[[ "$(ncalls)" -eq 0 ]]; check "empty version makes no curl call" "$?" "$(cat "${calls}")"
[[ "$( (export CRUCIBLE_TOOL_VERSION=; resolve_terraform_bin 2>/dev/null) )" == "terraform" ]]; check "empty version returns terraform" "$?" ""

reset; zname191="$(tofu_zip_name 1.9.1)"
set_tofu 1.9.1 tofu-1.9.1.zip "$(good_line tofu-1.9.1.zip "${zname191}")"
expect "1.9.1 (adjacent to baked 1.9.0) takes the verified download path" 0 "${VERSIONED_DIR}/tofu-1.9.1" 1.9.1 resolve_opentofu_bin
[[ "$(ncalls)" -eq 2 ]]; check "adjacent version made exactly the two downloads" "$?" "$(cat "${calls}")"

# ── Terraform and Terragrunt use exactly the vendor sums URLs ────────────────
reset
route "$(tf_url 1.9.8)" 200 "${fx}/terraform-1.9.8.zip"
route "$(tf_sums 1.9.8)" 200 "$(sums_file "$(good_line terraform-1.9.8.zip "$(tf_name 1.9.8)")")"
expect "good terraform 1.9.8" 0 "${VERSIONED_DIR}/terraform-1.9.8" 1.9.8 resolve_terraform_bin
[[ "$(sed -n 1p "${calls}")" == "https://releases.hashicorp.com/terraform/1.9.8/terraform_1.9.8_linux_${arch}.zip" \
   && "$(sed -n 2p "${calls}")" == "https://releases.hashicorp.com/terraform/1.9.8/terraform_1.9.8_SHA256SUMS" ]]
check "terraform requests exactly the binary then the HashiCorp sums URL" "$?" "$(cat "${calls}")"

reset
route "$(tf_url 1.9.8)" 200 "${fx}/terraform-1.9.8.zip"; route "$(tf_sums 1.9.8)" 404
expect_fail "terraform without sums fails" "no checksum file is published for terraform v1.9.8" 1.9.8 resolve_terraform_bin

reset
route "$(tg_url 0.68.0)" 200 "${fx}/terragrunt-0.68.0"
route "$(tg_sums 0.68.0)" 200 "$(sums_file "$(good_line terragrunt-0.68.0 "$(tg_name)")")"
expect "good terragrunt 0.68.0" 0 "${VERSIONED_DIR}/terragrunt-0.68.0" 0.68.0 resolve_terragrunt_bin
[[ "$(sed -n 1p "${calls}")" == "https://github.com/gruntwork-io/terragrunt/releases/download/v0.68.0/terragrunt_linux_${arch}" \
   && "$(sed -n 2p "${calls}")" == "https://github.com/gruntwork-io/terragrunt/releases/download/v0.68.0/SHA256SUMS" ]]
check "terragrunt requests exactly the binary then the Gruntwork sums URL" "$?" "$(cat "${calls}")"
p="$(export CRUCIBLE_TOOL_VERSION=0.68.0; resolve_terragrunt_bin 2>/dev/null)"
[[ -x "${p}" && "$("${p}")" == *"v0.68.0"* ]]; check "resolved terragrunt runs" "$?" "${p}"

reset
route "$(tg_url 0.18.0)" 200 "${fx}/terragrunt-0.68.0"; route "$(tg_sums 0.18.0)" 404
expect_fail "terragrunt with no sums file fails" "no checksum file is published for terragrunt v0.18.0" 0.18.0 resolve_terragrunt_bin

reset
expect "terragrunt empty version returns the baked path" 0 "/usr/local/bin/terragrunt" "" resolve_terragrunt_bin
expect "terragrunt baked version returns the baked path" 0 "/usr/local/bin/terragrunt" 0.72.1 resolve_terragrunt_bin
[[ "$(ncalls)" -eq 0 ]]; check "terragrunt baked paths make no curl call" "$?" "$(cat "${calls}")"

# ── Baked-versions file ──────────────────────────────────────────────────────
saved="${BAKED_VERSIONS_FILE}"
BAKED_VERSIONS_FILE="${work}/nope"
reset
expect "missing baked-versions file fails closed" 1 "baked opentofu version missing from ${work}/nope; pull the runner image again" 1.9.1 resolve_opentofu_bin
[[ "$(ncalls)" -eq 0 ]]; check "no download without a baked version" "$?" "$(cat "${calls}")"
BAKED_VERSIONS_FILE="${saved}"

# ── Fail-open guard: a failed resolver stops the run ─────────────────────────
run_tf_generic() { echo "ran $1" >> "${ran}"; }
reset
route "$(tofu_url 1.8.8)" 200 "${fx}/tofu-1.8.8.zip"; route "$(tofu_sums 1.8.8)" 404
expect "run_opentofu with a failing resolver exits non-zero" 1 "no checksum file is published" 1.8.8 run_opentofu
[[ ! -e "${ran}" ]]; check "run_tf_generic never ran after a failed opentofu resolver" "$?" "$(cat "${ran}" 2>/dev/null)"
reset
route "$(tf_url 1.9.8)" 404
expect "run_terraform with a failing resolver exits non-zero" 1 "failed to download terraform v1.9.8" 1.9.8 run_terraform
[[ ! -e "${ran}" ]]; check "run_tf_generic never ran after a failed terraform resolver" "$?" "$(cat "${ran}" 2>/dev/null)"
reset
expect "run_opentofu with the baked version runs tofu" 0 "" 1.9.0 run_opentofu
[[ "$(cat "${ran}" 2>/dev/null)" == "ran tofu" ]]; check "baked run reached run_tf_generic with tofu" "$?" "$(cat "${ran}" 2>/dev/null)"

# ── Drift and bypass guards ──────────────────────────────────────────────────
! grep -q '0\.72\.1' "${entry}"; check "entrypoint holds no hardcoded Terragrunt version" "$?" ""
tgver="$(sed -n 's/^ARG TERRAGRUNT_VERSION=//p' "${dockerfile}")"
[[ "${tgver}" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]; check "Dockerfile has a TERRAGRUNT_VERSION" "$?" "${tgver}"
drift=0
for t in OPENTOFU TERRAFORM TERRAGRUNT PULUMI INFRACOST ANSIBLE; do
    lower="$(echo "${t}" | tr 'A-Z' 'a-z')"
    grep -q "\"${lower}=\${${t}_VERSION}\"" "${dockerfile}" || { echo "  baked-versions line for ${lower} does not use ${t}_VERSION"; drift=1; }
done
check "Dockerfile writes every baked-versions line from its version ARG" "${drift}" ""
! grep -nE 'SKIP_VERIFY|INSECURE|NO_VERIFY|_BASE_URL|MIRROR' "${entry}" "${dockerfile}"; check "no verification bypass or mirror variable" "$?" ""

if [[ "${failures}" -ne 0 ]]; then
    echo "${failures} case(s) failed"
    exit 1
fi
echo "PASS"
