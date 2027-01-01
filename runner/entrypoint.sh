#!/usr/bin/env bash
# Crucible IAP — Runner Entrypoint
# Executed inside the ephemeral job container.
# All env vars are injected by the dispatcher at container spawn time.
set -euo pipefail

log()  { echo "[crucible-runner] $*" >&2; }
fail() { log "ERROR: $*"; exit 1; }

# Keep the engine and its plugins in one process group. SIGINT lets the engine
# release its state lock without terminating providers before it can do so.
supervise() {
    local job_pid status=0 interrupted=0
    set -m
    (
        trap 'log "run canceled"; exit 143' INT TERM
        "$@"
    ) &
    job_pid=$!
    set +m
    trap 'if (( interrupted == 0 )); then interrupted=1; kill -INT -- "-$job_pid" 2>/dev/null || true; fi' TERM INT
    while :; do
        wait "$job_pid" || status=$?
        # A signal interrupts wait before the child has exited; keep waiting
        # until the engine has handled its one interrupt and released its lock.
        if ! kill -0 "$job_pid" 2>/dev/null; then break; fi
    done
    trap - TERM INT
    if (( interrupted )); then return 143; fi
    return "$status"
}

# ── Validate required environment ────────────────────────────────────────────
: "${CRUCIBLE_RUN_ID:?CRUCIBLE_RUN_ID is required}"
: "${CRUCIBLE_STACK_ID:?CRUCIBLE_STACK_ID is required}"
: "${CRUCIBLE_API_URL:?CRUCIBLE_API_URL is required}"
: "${CRUCIBLE_JOB_TOKEN:?CRUCIBLE_JOB_TOKEN is required}"
: "${CRUCIBLE_TOOL:?CRUCIBLE_TOOL is required}"
: "${CRUCIBLE_REPO_URL:?CRUCIBLE_REPO_URL is required}"
CRUCIBLE_REPO_BRANCH="${CRUCIBLE_REPO_BRANCH:-main}"
CRUCIBLE_PROJECT_ROOT="${CRUCIBLE_PROJECT_ROOT:-.}"
CRUCIBLE_RUN_TYPE="${CRUCIBLE_RUN_TYPE:-tracked}"
CRUCIBLE_VCS_TOKEN="${CRUCIBLE_VCS_TOKEN:-}"

# ── Validate the tool version before any URL or path is built (SEC-06) ───────
# Same pattern as api/internal/toolversion (runner/tests/tool_version_test.sh
# keeps them identical). Assigned unconditionally so a stack env var named
# TOOL_VERSION_RE cannot replace it. Empty means the version baked into the image.
TOOL_VERSION_RE='^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z]+(\.[0-9A-Za-z]+)*)?$'
validate_tool_version() {
    local LC_ALL=C
    local v="${CRUCIBLE_TOOL_VERSION:-}"
    [[ -z "${v}" ]] && return 0
    if (( ${#v} <= 64 )) && [[ "${v}" =~ ${TOOL_VERSION_RE} ]]; then
        return 0
    fi
    # Printable copy for the log: bash-native, because the image's busybox tr
    # does not honour [:print:].
    local printable="${v//[^[:print:]]/?}"
    printable="${printable:0:64}"
    fail "invalid tool_version '${printable}': must be MAJOR.MINOR.PATCH with an optional pre-release suffix such as 1.9.0 or 1.10.0-rc1, without a leading v; fix or clear tool_version on the stack"
}
validate_tool_version

# ── Choose the Pulumi state backend ──────────────────────────────────────────
# Without PULUMI_BACKEND_URL, Crucible holds the state and this run reaches it
# with its own job token. Nothing falls back: if the API is unavailable or
# refuses, the run stops. This must happen before any Pulumi command.
PULUMI_STATE_MODE=external
configure_pulumi_backend() {
    local url="${PULUMI_BACKEND_URL:-}"
    # Whitespace-only counts as unset.
    if [[ -n "${url//[[:space:]]/}" ]]; then return 0; fi
    PULUMI_STATE_MODE=managed
    export PULUMI_BACKEND_URL="${CRUCIBLE_API_URL%/}/api/v1/pulumi"
    export PULUMI_ACCESS_TOKEN="${CRUCIBLE_JOB_TOKEN}"
    export PULUMI_FALLBACK_TO_STATE_SECRETS_MANAGER=true
    # Either would stop checkpoints from reaching Crucible.
    unset PULUMI_SKIP_CHECKPOINTS PULUMI_API
}
if [[ "${CRUCIBLE_TOOL}" == "pulumi" ]]; then configure_pulumi_backend; fi

API_HEADERS=(
    -H "Authorization: Bearer ${CRUCIBLE_JOB_TOKEN}"
    -H "Content-Type: application/json"
)

# ── Helper: report intermediate status ───────────────────────────────────────
report_status() {
    local status="$1" required="${2:-false}"
    log "reporting status: ${status}"
    curl -sf -X POST "${CRUCIBLE_API_URL}/api/v1/internal/runs/${CRUCIBLE_RUN_ID}/status" \
        "${API_HEADERS[@]}" \
        -d "{\"status\":\"${status}\"}" \
        || {
            log "warn: failed to report status ${status}"
            [[ "${required}" != true ]]
        }
}

# ── Helper: upload plan artifact ─────────────────────────────────────────────
upload_plan() {
    local plan_file="$1"
    if [[ -f "${plan_file}" ]]; then
        log "uploading plan artifact"
        curl -sf -X POST "${CRUCIBLE_API_URL}/api/v1/internal/runs/${CRUCIBLE_RUN_ID}/plan" \
            -H "Authorization: Bearer ${CRUCIBLE_JOB_TOKEN}" \
            -H "Content-Type: application/octet-stream" \
            --data-binary "@${plan_file}" \
            || log "warn: plan upload failed"
    fi
}

upload_plan_json() {
    local bin="$1"
    local plan_file="$2"
    [[ -f "${plan_file}" ]] || return 0
    log "generating plan JSON"
    if ! "${bin}" show -json "${plan_file}" > /workspace/plan.json 2>/dev/null; then
        log "warn: plan JSON generation failed — skipping"
        return 0
    fi
    log "uploading plan JSON for diff"
    curl -sf -X POST "${CRUCIBLE_API_URL}/api/v1/internal/runs/${CRUCIBLE_RUN_ID}/plan-json" \
        -H "Authorization: Bearer ${CRUCIBLE_JOB_TOKEN}" \
        -H "Content-Type: application/json" \
        --data-binary "@/workspace/plan.json" \
        || log "warn: plan JSON upload failed"
    report_plan_counts /workspace/plan.json
}

# Count resource changes in a Terraform/OpenTofu plan JSON and report them, so
# PR comments show real numbers. A replacement ("delete" and "create") counts as
# one add and one destroy, matching the "Plan: N to add, N to destroy" line.
report_plan_counts() {
    local json_file="$1"
    local counts
    if ! counts=$(jq -c '[.resource_changes[]?.change.actions] as $a
        | {add: ([$a[] | select(index("create"))] | length),
           change: ([$a[] | select(index("update"))] | length),
           destroy: ([$a[] | select(index("delete"))] | length)}' "${json_file}" 2>/dev/null); then
        log "warn: could not count plan changes — skipping summary"
        return 0
    fi
    log "plan summary: ${counts}"
    curl -sf -X POST "${CRUCIBLE_API_URL}/api/v1/internal/runs/${CRUCIBLE_RUN_ID}/plan-summary" \
        "${API_HEADERS[@]}" \
        -d "${counts}" \
        || log "warn: failed to report plan summary"
}

# ── Infracost ─────────────────────────────────────────────────────────────────
# Runs after upload_plan_json has saved /workspace/plan.json.
# Reports monthly cost add/remove to the Crucible cost API.
# Silently skipped when INFRACOST_API_KEY is unset or infracost is not installed.
report_infracost() {
    [[ -n "${INFRACOST_API_KEY:-}" ]] || return 0
    [[ -f /workspace/plan.json ]] || { log "info: no plan JSON — skipping Infracost"; return 0; }
    command -v infracost &>/dev/null || { log "warn: infracost binary not found — skipping cost estimate"; return 0; }

    log "running infracost breakdown"
    local cost_json
    if ! cost_json=$(infracost breakdown --path /workspace/plan.json --format json 2>/tmp/infracost.err); then
        log "warn: infracost breakdown failed — $(head -3 /tmp/infracost.err 2>/dev/null)"
        return 0
    fi

    local currency diff cost_add cost_remove
    currency=$(printf '%s' "${cost_json}" | jq -r '.currency // "USD"')
    diff=$(printf '%s' "${cost_json}"     | jq -r '.diffTotalMonthlyCost // "0"')
    cost_add=$(printf '%s'    "${diff}" | awk '{v=$1+0; printf "%.4f", (v>0)?v:0}')
    cost_remove=$(printf '%s' "${diff}" | awk '{v=$1+0; printf "%.4f", (v<0)?-v:0}')

    log "infracost: add=${cost_add} remove=${cost_remove} currency=${currency}"
    curl -sf -X POST "${CRUCIBLE_API_URL}/api/v1/internal/runs/${CRUCIBLE_RUN_ID}/cost" \
        "${API_HEADERS[@]}" \
        -d "{\"monthly_cost_add\":${cost_add},\"monthly_cost_change\":0,\"monthly_cost_remove\":${cost_remove},\"currency\":\"${currency}\"}" \
        || log "warn: failed to report infracost data"

    # Per-resource breakdown — extract from .projects[].diff.resources[].
    # Each entry: address, resource_type, monthlyCost (after), pastMonthlyCost
    # (before), monthlyCost - pastMonthlyCost (delta), hourlyCost.
    local resources_payload
    resources_payload=$(printf '%s' "${cost_json}" | jq -c --arg currency "${currency}" '
        {
            currency: $currency,
            resources: [
                .projects[]?.diff?.resources[]?
                | select(.name != null)
                | {
                    address: .name,
                    resource_type: (.resourceType // ""),
                    monthly_cost: ((.monthlyCost // "0") | tonumber),
                    monthly_cost_before: ((.pastMonthlyCost // "0") | tonumber),
                    monthly_cost_delta: (((.monthlyCost // "0") | tonumber) - ((.pastMonthlyCost // "0") | tonumber)),
                    hourly_cost: ((.hourlyCost // "0") | tonumber)
                  }
            ]
        }
    ' 2>/dev/null)

    if [[ -n "${resources_payload}" ]] && [[ "$(printf '%s' "${resources_payload}" | jq '.resources | length')" != "0" ]]; then
        curl -sf -X POST "${CRUCIBLE_API_URL}/api/v1/internal/runs/${CRUCIBLE_RUN_ID}/cost-resources" \
            "${API_HEADERS[@]}" \
            -d "${resources_payload}" \
            || log "warn: failed to report per-resource infracost data"
    fi
}

# ── Provider cache (OpenTofu / Terraform) ────────────────────────────────────
# Providers are stored in MinIO keyed by their path relative to TF_PLUGIN_CACHE_DIR.
# Each run restores cached providers before init (so init skips registry downloads)
# and uploads any newly-downloaded providers after init.

PROVIDER_CACHE_DIR="/workspace/.provider-cache"
# A cache key must be a plain relative path: slash-separated segments that all
# match this class. Identical to cacheSegRE in api/internal/storage/storage.go
# (runner/tests/provider_cache_guard_test.sh keeps them equal). Assigned
# unconditionally so a stack env var named CACHE_SEG_RE cannot replace it.
CACHE_SEG_RE='^[A-Za-z0-9._+:@~-]+$'

# cache_key_ok <key>: succeeds only for a key the API would also accept.
# Never trust a key from the list response: it becomes a path in this container.
cache_key_ok() {
    local LC_ALL=C
    local rest="$1" seg
    (( ${#rest} >= 1 && ${#rest} <= 1024 )) || return 1
    [[ "${rest}" == /* ]] && return 1
    while :; do
        seg="${rest%%/*}"
        [[ -n "${seg}" && "${seg}" != "." && "${seg}" != ".." && "${seg}" =~ ${CACHE_SEG_RE} ]] || return 1
        [[ "${rest}" == */* ]] || break
        rest="${rest#*/}"
    done
    return 0
}
# Keys fetched during restore are reused by save to avoid a second round-trip.
_PROVIDER_CACHE_KEYS=""

restore_provider_cache() {
    log "restoring provider cache"
    mkdir -p "${PROVIDER_CACHE_DIR}"

    local platform
    platform="$(uname -s | tr '[:upper:]' '[:lower:]')_$(uname -m | sed 's/x86_64/amd64/;s/aarch64/arm64/')"

    _PROVIDER_CACHE_KEYS=$(curl -sf \
        -H "Authorization: Bearer ${CRUCIBLE_JOB_TOKEN}" \
        "${CRUCIBLE_API_URL}/api/v1/internal/provider-cache?platform=${platform}" \
        | jq -r '.keys[]') || { log "warn: could not fetch provider cache list — skipping restore"; return 0; }

    local count=0
    while IFS= read -r key; do
        [[ -z "$key" ]] && continue
        if ! cache_key_ok "$key"; then
            log "warn: skipping a provider cache key that is not a plain relative path"
            continue
        fi
        local dest="${PROVIDER_CACHE_DIR}/${key}"
        if [[ ! -f "$dest" ]]; then
            mkdir -p "$(dirname "$dest")"
            if curl -sf \
                -H "Authorization: Bearer ${CRUCIBLE_JOB_TOKEN}" \
                "${CRUCIBLE_API_URL}/api/v1/internal/provider-cache/${key}" \
                -o "$dest"; then
                chmod +x "$dest"
                count=$(( count + 1 ))
            else
                log "warn: failed to download provider ${key} — will download from registry"
                rm -f "$dest"
            fi
        fi
    done <<< "${_PROVIDER_CACHE_KEYS}"

    log "provider cache: restored ${count} provider(s) from cache"
}

save_provider_cache() {
    [[ -d "${PROVIDER_CACHE_DIR}" ]] || return 0
    log "updating provider cache"

    local count=0
    while IFS= read -r file; do
        local key="${file#"${PROVIDER_CACHE_DIR}"/}"
        if ! cache_key_ok "$key"; then
            log "warn: not caching a provider file whose path is not a plain relative key"
            continue
        fi
        if ! grep -qxF "$key" <<< "${_PROVIDER_CACHE_KEYS}"; then
            local http_code
            http_code=$(curl -s -o /dev/null -w "%{http_code}" -X PUT \
                -H "Authorization: Bearer ${CRUCIBLE_JOB_TOKEN}" \
                -H "Content-Type: application/octet-stream" \
                --data-binary "@${file}" \
                "${CRUCIBLE_API_URL}/api/v1/internal/provider-cache/${key}")
            if [[ "${http_code}" == "204" ]]; then
                count=$(( count + 1 ))
            else
                log "warn: failed to cache provider ${key} (HTTP ${http_code})"
            fi
        fi
    done < <(find "${PROVIDER_CACHE_DIR}" -type f)

    log "provider cache: uploaded ${count} new provider(s)"
}

# ── Lifecycle hooks ───────────────────────────────────────────────────────────
# Executes an optional hook script injected as an env var by the dispatcher.
# The script runs in a bash subshell so it inherits all exported env vars but
# cannot modify the runner's shell state.
run_hook() {
    local name="$1"
    local script="${2:-}"
    [[ -n "${script}" ]] || return 0
    log "running ${name} hook"
    bash -c "${script}" || fail "${name} hook exited with error"
}

# ── State backend pre-check ──────────────────────────────────────────────────
# Reads the state endpoint once before init so a missing, unreachable or
# unauthorised backend stops the run with one clear line instead of the opaque
# "giving up after N attempts" from OpenTofu's HTTP client. The API answers 409 with a JSON
# {"error": "..."} when a stack has recorded state history but no state object
# (SEC-10): that message is printed as is. Needs TF_HTTP_ADDRESS, TF_HTTP_USERNAME
# and TF_HTTP_PASSWORD. Documentation for the 409 case:
#   https://github.com/Forged-in-Feathers-Technology/crucible-iap/blob/main/docs/operator-guide.md#restore-missing-state
check_state_backend() {
    local restore_url="https://github.com/Forged-in-Feathers-Technology/crucible-iap/blob/main/docs/operator-guide.md#restore-missing-state"
    local body_file code curl_rc=0 msg
    body_file="$(mktemp)"
    log "checking state backend connectivity..."
    # No -f: the body of an error response is what tells the operator what is wrong.
    # The curl exit status is kept apart from the HTTP status so a connection
    # failure (for example exit 7) is never mistaken for a status code.
    # --max-filesize bounds how much of the state document lands in the temp file:
    # the state holds secrets and can be megabytes, and OpenTofu downloads it again
    # at init, so pulling all of it here under --max-time 30 would tie the
    # pre-check to state size.
    code=$(curl -s --connect-timeout 10 --max-time 30 --max-filesize 65536 \
        -o "${body_file}" -w '%{http_code}' \
        -u "${TF_HTTP_USERNAME}:${TF_HTTP_PASSWORD}" \
        "${TF_HTTP_ADDRESS}") || curl_rc=$?
    # curl raises exit 63 (--max-filesize exceeded) only after the status line and
    # headers arrived, so it is a size verdict from a server that answered, not a
    # connection failure (CR-01). With a real HTTP status, dispatch on it below.
    if [[ "${curl_rc}" -eq 63 && "${code}" =~ ^[1-5][0-9][0-9]$ ]]; then
        curl_rc=0
    fi
    if [[ "${curl_rc}" -ne 0 ]]; then
        rm -f "${body_file}"
        fail "state backend unreachable — cannot connect to ${TF_HTTP_ADDRESS} (curl exit ${curl_rc})"
    fi
    case "${code}" in
        200|204)
            rm -f "${body_file}"
            log "state backend: ok (${code})"
            ;;
        401|403)
            rm -f "${body_file}"
            fail "state backend auth failed (${code}) — check CRUCIBLE_SECRET_KEY matches between API and runner config"
            ;;
        409)
            msg="$(jq -r '.error // empty' "${body_file}" 2>/dev/null || true)"
            rm -f "${body_file}"
            if [[ -z "${msg}" ]]; then
                msg="state missing (HTTP 409) — see ${restore_url}"
            fi
            fail "${msg}"
            ;;
        *)
            rm -f "${body_file}"
            log "state backend returned ${code} — continuing; OpenTofu will report the error if it persists"
            ;;
    esac
}

# ── OpenTofu / Terraform shared logic ────────────────────────────────────────
run_tf_generic() {
    local bin="$1"
    log "tool=${bin} run_type=${CRUCIBLE_RUN_TYPE}"
    log "version: $(${bin} version -json 2>/dev/null | grep -o '"terraform_version":"[^"]*"' | cut -d'"' -f4 || ${bin} version 2>&1 | head -1)"

    # Point Terraform HTTP backend at Crucible's state API.
    # Runner JWT is accepted as password (aud=runner, stack_id claim validated).
    export TF_HTTP_ADDRESS="${CRUCIBLE_API_URL}/api/v1/state/${CRUCIBLE_STACK_ID}"
    export TF_HTTP_LOCK_ADDRESS="${TF_HTTP_ADDRESS}"
    export TF_HTTP_UNLOCK_ADDRESS="${TF_HTTP_ADDRESS}"
    export TF_HTTP_USERNAME="${CRUCIBLE_STACK_ID}"
    export TF_HTTP_PASSWORD="${CRUCIBLE_JOB_TOKEN}"
    export TF_IN_AUTOMATION=1
    export TF_INPUT=0

    log "state backend: ${TF_HTTP_ADDRESS}"

    check_state_backend

    # Inject an override file that forces the HTTP backend.
    # TF_HTTP_* env vars are only read when the backend type is "http" — if the
    # user's code omits a backend block entirely (or uses a different backend),
    # Terraform silently writes state to the ephemeral tmpfs and it is lost.
    # Writing to crucible_backend_override.tf.json (cwd = WORKDIR at call time)
    # ensures the HTTP backend is always selected. TF_HTTP_* env vars then supply
    # all the actual settings so an empty block is sufficient.
    cat > crucible_backend_override.tf.json <<'TFEOF'
{
  "terraform": [{
    "backend": [{"http": [{}]}]
  }]
}
TFEOF

    export TF_PLUGIN_CACHE_DIR="${PROVIDER_CACHE_DIR}"
    restore_provider_cache

    log "initialising"
    ${bin} init -no-color -reconfigure

    save_provider_cache

    case "${CRUCIBLE_RUN_TYPE}" in
        destroy)
            log "planning destroy"
            report_status "planning"
            run_hook "pre_plan" "${CRUCIBLE_HOOK_PRE_PLAN:-}"
            ${bin} plan -no-color -destroy -out=/workspace/plan.tfplan
            upload_plan /workspace/plan.tfplan
            upload_plan_json "${bin}" /workspace/plan.tfplan
            report_infracost
            run_hook "post_plan" "${CRUCIBLE_HOOK_POST_PLAN:-}"
            log "plan complete — awaiting confirmation before destroy"
            ;;

        apply)
            # Second phase: a confirmed run re-enqueues with run_type=apply.
            # Download the saved plan and apply it.
            log "applying saved plan"
            report_status "applying"
            curl -sf "${CRUCIBLE_API_URL}/api/v1/internal/runs/${CRUCIBLE_RUN_ID}/plan" \
                -H "Authorization: Bearer ${CRUCIBLE_JOB_TOKEN}" \
                -o /workspace/plan.tfplan \
                || fail "failed to download plan artifact"
            run_hook "pre_apply" "${CRUCIBLE_HOOK_PRE_APPLY:-}"
            ${bin} apply -no-color /workspace/plan.tfplan
            run_hook "post_apply" "${CRUCIBLE_HOOK_POST_APPLY:-}"
            ;;

        proposed)
            # Plan only — no apply, no confirmation needed.
            log "running plan (proposed)"
            report_status "planning"
            run_hook "pre_plan" "${CRUCIBLE_HOOK_PRE_PLAN:-}"
            ${bin} plan -no-color -out=/workspace/plan.tfplan
            upload_plan /workspace/plan.tfplan
            upload_plan_json "${bin}" /workspace/plan.tfplan
            report_infracost
            run_hook "post_plan" "${CRUCIBLE_HOOK_POST_PLAN:-}"
            ;;

        tracked|*)
            # Default: plan, upload, then wait for human confirmation.
            log "running plan"
            report_status "planning"
            run_hook "pre_plan" "${CRUCIBLE_HOOK_PRE_PLAN:-}"
            ${bin} plan -no-color -out=/workspace/plan.tfplan
            upload_plan /workspace/plan.tfplan
            upload_plan_json "${bin}" /workspace/plan.tfplan
            report_infracost
            run_hook "post_plan" "${CRUCIBLE_HOOK_POST_PLAN:-}"
            log "plan complete — awaiting confirmation"
            ;;
    esac
}

# ── Verified tool versions (SEC-05) ──────────────────────────────────────────
# The versions baked into the image come from one root-owned file written by the
# Dockerfile, so this script holds no second copy of any version. Both variables
# are assigned unconditionally so a stack env var of the same name cannot
# redirect them. There is deliberately no setting that skips a check or changes
# where tools are downloaded from.
BAKED_VERSIONS_FILE=/usr/local/share/crucible/baked-versions
VERSIONED_DIR=/tmp/versioned

# baked_lookup <tool>: print the baked version, or nothing when absent.
baked_lookup() {
    awk -F= -v k="$1" '$1 == k { print $2; exit }' "${BAKED_VERSIONS_FILE}" 2>/dev/null || true
}

# baked_version <tool>: the version of <tool> baked into this image.
baked_version() {
    local tool="$1" v
    v="$(baked_lookup "${tool}")"
    [[ -n "${v}" ]] || fail "baked ${tool} version missing from ${BAKED_VERSIONS_FILE}; pull the runner image again"
    printf '%s\n' "${v}"
}

# tool_remedy <tool>: the closing text of every verification failure line.
tool_remedy() {
    local b
    b="$(baked_lookup "$1")"
    printf "clear this stack's tool_version to use the baked %s %s, or choose a version that publishes checksums" "$1" "${b:-version}"
}

# verify_download <tool> <ver> <file> <name> <sums-url>
# Returns only when the SHA-256 of <file> equals the value the vendor publishes
# for the exact filename <name>. Every other outcome deletes <file> and fails.
verify_download() {
    local tool="$1" ver="$2" file="$3" name="$4" url="$5"
    local remedy sums code hashes want got n
    remedy="$(tool_remedy "${tool}")"
    mkdir -p "${VERSIONED_DIR}" || fail "cannot create ${VERSIONED_DIR}"
    sums="$(mktemp "${VERSIONED_DIR}/sums.XXXXXX")" || { rm -f "${file}"; fail "cannot create a temp file for the checksum file; ${remedy}"; }
    code="$(curl -sSL --proto '=https' --proto-redir '=https' --max-redirs 5 \
            --connect-timeout 10 --max-time 60 --max-filesize 1048576 \
            -o "${sums}" -w '%{http_code}' "${url}" 2>/dev/null)" || code="000"
    case "${code}" in
        200) ;;
        404) rm -f "${sums}" "${file}"; fail "no checksum file is published for ${tool} v${ver}; ${remedy}" ;;
        *)   rm -f "${sums}" "${file}"; fail "checksum file for ${tool} v${ver} could not be fetched (HTTP ${code}); ${remedy}" ;;
    esac
    # Exact filename match only; a leading * marks sha256sum binary mode.
    hashes="$(awk -v f="${name}" '{ sub(/\r$/, "") } $2 == f || $2 == "*" f { print tolower($1) }' "${sums}" | sort -u)"
    rm -f "${sums}"
    n="$(printf '%s' "${hashes}" | grep -c . || true)"
    if (( n > 1 )); then
        rm -f "${file}"
        fail "checksum file lists conflicting hashes for ${name}; ${remedy}"
    fi
    want="${hashes}"
    [[ "${want}" =~ ^[0-9a-f]{64}$ ]] || { rm -f "${file}"; fail "checksum file has no entry for ${name}; ${remedy}"; }
    got="$(sha256sum "${file}" | awk '{ print $1 }')" || { rm -f "${file}"; fail "could not hash ${name}; ${remedy}"; }
    [[ "${got}" == "${want}" ]] || { rm -f "${file}"; fail "checksum mismatch for ${name} (expected ${want:0:12}..., got ${got:0:12}...); ${remedy}"; }
}

# download_verified <tool> <ver> <url> <name> <sums-url> <out>
# Fetches the binary first, then verifies it against the vendor sums file, then
# moves it to <out>. Nothing unverified is ever left at <out>.
download_verified() {
    local tool="$1" ver="$2" url="$3" name="$4" sums_url="$5" out="$6"
    local tmp="${VERSIONED_DIR}/dl-${tool}-${ver}.$$"
    mkdir -p "${VERSIONED_DIR}" || fail "cannot create ${VERSIONED_DIR}"
    log "downloading ${tool} v${ver}"
    if ! curl -fsSL --proto '=https' --proto-redir '=https' --max-redirs 5 \
            --connect-timeout 10 --max-time 600 -o "${tmp}" "${url}"; then
        rm -f "${tmp}"
        fail "failed to download ${tool} v${ver}; $(tool_remedy "${tool}")"
    fi
    verify_download "${tool}" "${ver}" "${tmp}" "${name}" "${sums_url}"
    mv "${tmp}" "${out}" || { rm -f "${tmp}"; fail "failed to store ${tool} v${ver}"; }
}

# fetch_zip_tool <tool> <member> <ver> <url> <name> <sums-url>: print the path of
# the verified binary <member> extracted from the vendor zip.
fetch_zip_tool() {
    local tool="$1" member="$2" ver="$3" url="$4" name="$5" sums_url="$6"
    local dest="${VERSIONED_DIR}/${member}-${ver}" zip tmpd
    zip="${dest}.zip"
    download_verified "${tool}" "${ver}" "${url}" "${name}" "${sums_url}" "${zip}" || exit 1
    tmpd="$(mktemp -d "${VERSIONED_DIR}/extract.XXXXXX")" || { rm -f "${zip}"; fail "failed to extract ${tool} v${ver}"; }
    if ! unzip -q "${zip}" "${member}" -d "${tmpd}" || ! mv "${tmpd}/${member}" "${dest}"; then
        rm -rf "${zip}" "${tmpd}"
        fail "failed to extract ${tool} v${ver}"
    fi
    chmod 0755 "${dest}"
    rm -rf "${zip}" "${tmpd}"
    printf '%s\n' "${dest}"
}

# Resolve the OpenTofu binary and print its path. An empty version, or one equal
# to the baked version, uses the baked binary with no network call; any other
# version is downloaded and verified, and a failure stops the run.
resolve_opentofu_bin() {
    local ver="${CRUCIBLE_TOOL_VERSION:-}" baked arch
    if [[ -z "${ver}" ]]; then echo "tofu"; return 0; fi
    baked="$(baked_version opentofu)" || exit 1
    if [[ "${ver}" == "${baked}" ]]; then echo "tofu"; return 0; fi
    arch="$(uname -m | sed 's/x86_64/amd64/;s/aarch64/arm64/')"
    fetch_zip_tool opentofu tofu "${ver}" \
        "https://github.com/opentofu/opentofu/releases/download/v${ver}/tofu_${ver}_linux_${arch}.zip" \
        "tofu_${ver}_linux_${arch}.zip" \
        "https://github.com/opentofu/opentofu/releases/download/v${ver}/tofu_${ver}_SHA256SUMS" || exit 1
}

# Same rules for Terraform.
resolve_terraform_bin() {
    local ver="${CRUCIBLE_TOOL_VERSION:-}" baked arch
    if [[ -z "${ver}" ]]; then echo "terraform"; return 0; fi
    baked="$(baked_version terraform)" || exit 1
    if [[ "${ver}" == "${baked}" ]]; then echo "terraform"; return 0; fi
    arch="$(uname -m | sed 's/x86_64/amd64/;s/aarch64/arm64/')"
    fetch_zip_tool terraform terraform "${ver}" \
        "https://releases.hashicorp.com/terraform/${ver}/terraform_${ver}_linux_${arch}.zip" \
        "terraform_${ver}_linux_${arch}.zip" \
        "https://releases.hashicorp.com/terraform/${ver}/terraform_${ver}_SHA256SUMS" || exit 1
}

run_opentofu() {
    local bin
    bin="$(resolve_opentofu_bin)" || exit 1
    run_tf_generic "${bin}"
}
run_terraform() {
    local bin
    bin="$(resolve_terraform_bin)" || exit 1
    run_tf_generic "${bin}"
}

# ── Terragrunt ────────────────────────────────────────────────────────────────

# Same rules for Terragrunt; the binary is a plain file, not a zip.
resolve_terragrunt_bin() {
    local ver="${CRUCIBLE_TOOL_VERSION:-}" baked arch dest
    if [[ -z "${ver}" ]]; then echo "/usr/local/bin/terragrunt"; return 0; fi
    baked="$(baked_version terragrunt)" || exit 1
    if [[ "${ver}" == "${baked}" ]]; then echo "/usr/local/bin/terragrunt"; return 0; fi
    arch="$(uname -m | sed 's/x86_64/amd64/;s/aarch64/arm64/')"
    dest="${VERSIONED_DIR}/terragrunt-${ver}"
    download_verified terragrunt "${ver}" \
        "https://github.com/gruntwork-io/terragrunt/releases/download/v${ver}/terragrunt_linux_${arch}" \
        "terragrunt_linux_${arch}" \
        "https://github.com/gruntwork-io/terragrunt/releases/download/v${ver}/SHA256SUMS" \
        "${dest}" || exit 1
    chmod 0755 "${dest}"
    printf '%s\n' "${dest}"
}

run_terragrunt() {
    local tg
    tg="$(resolve_terragrunt_bin)" || exit 1
    log "tool=terragrunt run_type=${CRUCIBLE_RUN_TYPE}"
    log "version: $(${tg} --version 2>&1 | head -1)"

    # Terragrunt manages its own state backend via remote_state blocks.
    # Point the underlying OpenTofu / Terraform HTTP backend at Crucible so that
    # stacks using the built-in state backend work without extra config.
    export TF_HTTP_ADDRESS="${CRUCIBLE_API_URL}/api/v1/state/${CRUCIBLE_STACK_ID}"
    export TF_HTTP_LOCK_ADDRESS="${TF_HTTP_ADDRESS}"
    export TF_HTTP_UNLOCK_ADDRESS="${TF_HTTP_ADDRESS}"
    export TF_HTTP_USERNAME="${CRUCIBLE_STACK_ID}"
    export TF_HTTP_PASSWORD="${CRUCIBLE_JOB_TOKEN}"
    export TF_IN_AUTOMATION=1
    export TF_INPUT=0

    check_state_backend

    case "${CRUCIBLE_RUN_TYPE}" in
        destroy)
            log "running terragrunt run-all plan -destroy"
            report_status "planning"
            run_hook "pre_plan" "${CRUCIBLE_HOOK_PRE_PLAN:-}"
            ${tg} run-all plan -destroy --terragrunt-non-interactive
            run_hook "post_plan" "${CRUCIBLE_HOOK_POST_PLAN:-}"
            log "plan complete — awaiting confirmation before destroy"
            ;;

        apply-destroy)
            log "running terragrunt run-all destroy"
            report_status "applying"
            run_hook "pre_apply" "${CRUCIBLE_HOOK_PRE_APPLY:-}"
            ${tg} run-all destroy --terragrunt-non-interactive --auto-approve
            run_hook "post_apply" "${CRUCIBLE_HOOK_POST_APPLY:-}"
            ;;

        apply)
            log "running terragrunt run-all apply"
            report_status "applying"
            run_hook "pre_apply" "${CRUCIBLE_HOOK_PRE_APPLY:-}"
            ${tg} run-all apply --terragrunt-non-interactive --auto-approve
            run_hook "post_apply" "${CRUCIBLE_HOOK_POST_APPLY:-}"
            ;;

        proposed)
            log "running terragrunt run-all plan (proposed)"
            report_status "planning"
            run_hook "pre_plan" "${CRUCIBLE_HOOK_PRE_PLAN:-}"
            ${tg} run-all plan --terragrunt-non-interactive
            run_hook "post_plan" "${CRUCIBLE_HOOK_POST_PLAN:-}"
            ;;

        tracked|*)
            log "running terragrunt run-all plan"
            report_status "planning"
            run_hook "pre_plan" "${CRUCIBLE_HOOK_PRE_PLAN:-}"
            ${tg} run-all plan --terragrunt-non-interactive
            run_hook "post_plan" "${CRUCIBLE_HOOK_POST_PLAN:-}"
            log "plan complete — awaiting confirmation"
            ;;
    esac
}

# ── Ansible ───────────────────────────────────────────────────────────────────

# Parse the PLAY RECAP block to extract aggregate change/failure counts.
# Ansible recap format per host:
#   hostname : ok=N  changed=N  unreachable=N  failed=N  skipped=N  ...
# We sum changed across all hosts and report it as the "change" count.
# Unreachable hosts are mapped to "destroy" (closest semantic for "lost").
report_ansible_summary() {
    local output_file="$1"
    local changed=0 failed=0 unreachable=0

    while IFS= read -r line; do
        if [[ "${line}" =~ changed=([0-9]+) ]];     then changed=$(( changed + BASH_REMATCH[1] )); fi
        if [[ "${line}" =~ failed=([0-9]+) ]];      then failed=$(( failed + BASH_REMATCH[1] )); fi
        if [[ "${line}" =~ unreachable=([0-9]+) ]]; then unreachable=$(( unreachable + BASH_REMATCH[1] )); fi
    done < "${output_file}"

    log "ansible summary: changed=${changed} failed=${failed} unreachable=${unreachable}"
    curl -sf -X POST "${CRUCIBLE_API_URL}/api/v1/internal/runs/${CRUCIBLE_RUN_ID}/plan-summary" \
        "${API_HEADERS[@]}" \
        -d "{\"add\":0,\"change\":${changed},\"destroy\":${unreachable}}" \
        || log "warn: failed to report plan summary"
}

run_ansible() {
    local playbook="${CRUCIBLE_ANSIBLE_PLAYBOOK:-site.yml}"
    log "tool=ansible run_type=${CRUCIBLE_RUN_TYPE}"
    log "version: $(ansible --version 2>&1 | head -1)"

    # Ephemeral containers have no persistent known_hosts — disable host key
    # checking so SSH-based playbooks don't stall waiting for user input.
    export ANSIBLE_HOST_KEY_CHECKING=False
    export ANSIBLE_FORCE_COLOR=True

    # Resolve inventory: explicit env var > auto-detect common repo paths > ansible defaults.
    local inv_args=()
    if [[ -n "${CRUCIBLE_ANSIBLE_INVENTORY:-}" ]]; then
        inv_args=(-i "${CRUCIBLE_ANSIBLE_INVENTORY}")
        log "inventory: ${CRUCIBLE_ANSIBLE_INVENTORY} (from CRUCIBLE_ANSIBLE_INVENTORY)"
    else
        for candidate in inventory.ini inventory.yml inventory.yaml inventory hosts hosts.ini; do
            if [[ -e "${candidate}" ]]; then
                inv_args=(-i "${candidate}")
                log "inventory: ${candidate} (auto-detected)"
                break
            fi
        done
        [[ ${#inv_args[@]} -gt 0 ]] || log "inventory: none found — using ansible defaults (implicit localhost)"
    fi

    case "${CRUCIBLE_RUN_TYPE}" in
        apply)
            # Second phase: download the check output for audit, then run the playbook for real.
            log "applying playbook: ${playbook}"
            report_status "applying"
            # Download the saved check output (best-effort — non-fatal if unavailable).
            curl -sf "${CRUCIBLE_API_URL}/api/v1/internal/runs/${CRUCIBLE_RUN_ID}/plan" \
                -H "Authorization: Bearer ${CRUCIBLE_JOB_TOKEN}" \
                -o /workspace/ansible_check.txt \
                || log "warn: could not retrieve check artifact (non-fatal)"
            ansible-playbook "${playbook}" "${inv_args[@]}"
            ;;

        apply-destroy)
            local teardown="${CRUCIBLE_ANSIBLE_DESTROY_PLAYBOOK:-}"
            [[ -n "${teardown}" ]] \
                || fail "destroy runs require CRUCIBLE_ANSIBLE_DESTROY_PLAYBOOK"
            log "applying teardown playbook: ${teardown}"
            report_status "applying"
            ansible-playbook "${teardown}" "${inv_args[@]}"
            ;;

        destroy)
            # Ansible has no built-in destroy semantics. A separate teardown
            # playbook must be provided via CRUCIBLE_ANSIBLE_DESTROY_PLAYBOOK.
            local teardown="${CRUCIBLE_ANSIBLE_DESTROY_PLAYBOOK:-}"
            [[ -n "${teardown}" ]] \
                || fail "destroy runs require CRUCIBLE_ANSIBLE_DESTROY_PLAYBOOK — Ansible has no built-in destroy operation"
            log "running destroy check: ${teardown}"
            report_status "planning"
            ansible-playbook "${teardown}" --check --diff "${inv_args[@]}" \
                2>&1 | tee /workspace/ansible_check.txt || {
                upload_plan /workspace/ansible_check.txt
                report_ansible_summary /workspace/ansible_check.txt
                fail "ansible destroy check failed"
            }
            upload_plan /workspace/ansible_check.txt
            report_ansible_summary /workspace/ansible_check.txt
            log "destroy check complete — awaiting confirmation"
            ;;

        proposed|tracked|*)
            # Check mode: preview changes without applying.
            # Output is captured and uploaded as the plan artifact so the UI
            # can display the diff and the operator can confirm before applying.
            log "running check: ${playbook}"
            report_status "planning"
            ansible-playbook "${playbook}" --check --diff "${inv_args[@]}" \
                2>&1 | tee /workspace/ansible_check.txt || {
                upload_plan /workspace/ansible_check.txt
                report_ansible_summary /workspace/ansible_check.txt
                fail "ansible-playbook --check failed"
            }
            upload_plan /workspace/ansible_check.txt
            report_ansible_summary /workspace/ansible_check.txt
            if [[ "${CRUCIBLE_RUN_TYPE}" == "proposed" ]]; then
                log "check complete (proposed — no apply)"
            else
                log "check complete — awaiting confirmation"
            fi
            ;;
    esac
}

# ── Pulumi ────────────────────────────────────────────────────────────────────

# Parse `pulumi preview --json` output and report the change summary to Crucible.
report_pulumi_summary() {
    local json_file="$1"
    local add=0 change=0 destroy=0
    if [[ -f "${json_file}" ]]; then
        add=$(jq -r '.changeSummary.create // 0' "${json_file}" 2>/dev/null || echo 0)
        change=$(jq -r '.changeSummary.update // 0' "${json_file}" 2>/dev/null || echo 0)
        destroy=$(jq -r '.changeSummary.delete // 0' "${json_file}" 2>/dev/null || echo 0)
    fi
    log "pulumi summary: create=${add} update=${change} delete=${destroy}"
    curl -sf -X POST "${CRUCIBLE_API_URL}/api/v1/internal/runs/${CRUCIBLE_RUN_ID}/plan-summary" \
        "${API_HEADERS[@]}" \
        -d "{\"add\":${add},\"change\":${change},\"destroy\":${destroy}}" \
        || log "warn: failed to report plan summary"
}

run_pulumi() {
    local stack="${CRUCIBLE_PULUMI_STACK:-crucible-${CRUCIBLE_STACK_ID}}"
    log "tool=pulumi run_type=${CRUCIBLE_RUN_TYPE}"
    log "version: $(pulumi version 2>&1)"

    # State passphrase is required — Pulumi encrypts stack config and secrets.
    [[ -n "${PULUMI_CONFIG_PASSPHRASE:-}" ]] \
        || fail "PULUMI_CONFIG_PASSPHRASE is required for Pulumi stacks — set it as a secret env var on this stack"

    # Store Pulumi's home directory on the tmpfs workspace so it can write
    # language plugins and credentials without hitting the read-only rootfs.
    export PULUMI_HOME=/workspace/.pulumi
    export PULUMI_SKIP_UPDATE_CHECK=1
    # HOME is not writable for the runner user, and language installs need a cache.
    export npm_config_cache="${npm_config_cache:-/workspace/.npm}"
    export PIP_CACHE_DIR="${PIP_CACHE_DIR:-/workspace/.cache/pip}"

    # The URL may carry credentials, so only the mode is logged.
    local init_args=()
    if [[ "${PULUMI_STATE_MODE}" == "managed" ]]; then
        log "state backend: held by Crucible"
        init_args=(--secrets-provider passphrase)
    else
        log "state backend: external (from the PULUMI_BACKEND_URL stack env var)"
    fi

    # Install language plugins and program dependencies (npm install, pip install, etc.)
    log "installing dependencies"
    pulumi install --non-interactive 2>&1 \
        || log "warn: pulumi install had warnings — continuing"

    case "${CRUCIBLE_RUN_TYPE}" in
        destroy|apply-destroy)
            # A destroy must use an existing stack.
            pulumi stack select "${stack}" --non-interactive || fail "cannot load Pulumi stack for destroy"
            ;;
        apply|proposed|tracked)
            pulumi stack select "${stack}" --non-interactive 2>/dev/null \
                || pulumi stack init "${stack}" --non-interactive ${init_args[@]+"${init_args[@]}"} \
                || fail "cannot load or create the Pulumi stack"
            ;;
        *)
            fail "unsupported Pulumi run type: ${CRUCIBLE_RUN_TYPE}"
            ;;
    esac
    log "stack: ${stack}"

    case "${CRUCIBLE_RUN_TYPE}" in
        apply|apply-destroy)
            local action="up" require_status=false
            if [[ "${CRUCIBLE_RUN_TYPE}" == "apply-destroy" ]]; then
                action="destroy"
                require_status=true
            fi
            log "applying Pulumi ${action}: ${stack}"
            report_status "applying" "${require_status}" || fail "cannot confirm Pulumi destroy is active"
            # Download the saved preview text for audit (best-effort).
            curl -sf "${CRUCIBLE_API_URL}/api/v1/internal/runs/${CRUCIBLE_RUN_ID}/plan" \
                -H "Authorization: Bearer ${CRUCIBLE_JOB_TOKEN}" \
                -o /workspace/pulumi_preview.txt \
                || log "warn: could not retrieve preview artifact (non-fatal)"
            pulumi "${action}" --yes --non-interactive --stack "${stack}" 2>&1
            ;;

        destroy)
            log "running destroy preview: ${stack}"
            report_status "planning"
            pulumi destroy --preview-only --diff --non-interactive --stack "${stack}" \
                2>&1 | tee /workspace/pulumi_preview.txt || {
                upload_plan /workspace/pulumi_preview.txt
                fail "pulumi destroy preview failed"
            }
            upload_plan /workspace/pulumi_preview.txt
            pulumi destroy --preview-only --json --non-interactive --stack "${stack}" \
                > /workspace/pulumi_preview.json 2>/dev/null || true
            report_pulumi_summary /workspace/pulumi_preview.json
            log "destroy preview complete — awaiting confirmation"
            ;;

        proposed|tracked)
            # Plan phase: run preview, capture text diff + JSON summary.
            log "running preview: ${stack}"
            report_status "planning"
            pulumi preview --diff --non-interactive --stack "${stack}" \
                2>&1 | tee /workspace/pulumi_preview.txt || {
                upload_plan /workspace/pulumi_preview.txt
                fail "pulumi preview failed"
            }
            upload_plan /workspace/pulumi_preview.txt
            # Second preview pass for machine-readable summary counts.
            pulumi preview --json --non-interactive --stack "${stack}" \
                > /workspace/pulumi_preview.json 2>/dev/null || true
            report_pulumi_summary /workspace/pulumi_preview.json
            if [[ "${CRUCIBLE_RUN_TYPE}" == "proposed" ]]; then
                log "preview complete (proposed — no apply)"
            else
                log "preview complete — awaiting confirmation"
            fi
            ;;
    esac
}

# ── OIDC token files ─────────────────────────────────────────────────────────
# Written here (inside the running container) rather than injected via
# CopyToContainer before start — tmpfs /tmp is only writable once running.
if [[ -n "${CRUCIBLE_OIDC_TOKEN:-}" ]]; then
    printf '%s' "${CRUCIBLE_OIDC_TOKEN}" > /tmp/oidc-token
    log "oidc: token written to /tmp/oidc-token"
fi
if [[ -n "${CRUCIBLE_OIDC_GCP_CREDENTIALS:-}" ]]; then
    printf '%s' "${CRUCIBLE_OIDC_GCP_CREDENTIALS}" > /tmp/gcp-credentials.json
    log "oidc: GCP credentials written to /tmp/gcp-credentials.json"
fi

# ── VCS authentication ────────────────────────────────────────────────────────
# If a VCS token is provided, write a .netrc so git picks it up automatically.
# Supports GitHub, GitLab, Gitea and any host that accepts token-based HTTP auth.
if [[ -n "${CRUCIBLE_VCS_TOKEN}" ]]; then
    log "VCS auth: configuring token authentication"
    # Extract host from repo URL (handles https://host/... and git@host:...)
    REPO_HOST=$(echo "${CRUCIBLE_REPO_URL}" | sed -E 's|https?://([^/]+)/.*|\1|; s|git@([^:]+):.*|\1|')
    log "VCS auth: writing .netrc for host ${REPO_HOST}"
    cat > /workspace/.netrc <<EOF
machine ${REPO_HOST}
login x-token
password ${CRUCIBLE_VCS_TOKEN}
EOF
    chmod 600 /workspace/.netrc
    export HOME=/workspace
    export GIT_CONFIG_NOSYSTEM=1
else
    log "VCS auth: none (public repo or no integration assigned)"
fi

trap 'log "run canceled"; exit 143' TERM INT

# A pull request run is approved for one commit. The branch may have moved
# since, so check out that commit or stop before anything from the repo runs.
checkout_pinned_commit() {
    local repo="$1" want="${CRUCIBLE_COMMIT_SHA:-}" head
    [[ -n "${want}" ]] || return 0
    [[ "${want}" =~ ^[0-9a-fA-F]{7,64}$ ]] || fail "invalid commit id for this run"
    want="${want,,}"
    head="$(git -C "${repo}" rev-parse HEAD)" || fail "cannot read the cloned commit"
    if [[ "${head}" != "${want}"* ]]; then
        log "branch has moved; fetching approved commit ${want}"
        git -C "${repo}" fetch --depth=1 origin "${want}" 2>&1 \
            || fail "approved commit ${want} is no longer available; push again to start a new run"
        git -C "${repo}" checkout --quiet --detach FETCH_HEAD || fail "cannot check out commit ${want}"
        head="$(git -C "${repo}" rev-parse HEAD)" || fail "cannot read the checked out commit"
        [[ "${head}" == "${want}"* ]] || fail "checked out ${head}, expected ${want}"
    fi
    log "pinned to commit ${head}"
}

# ── Clone repository ──────────────────────────────────────────────────────────
log "cloning ${CRUCIBLE_REPO_URL} @ ${CRUCIBLE_REPO_BRANCH}"
git clone --depth=1 --branch "${CRUCIBLE_REPO_BRANCH}" \
    "${CRUCIBLE_REPO_URL}" /workspace/repo 2>&1 \
    || fail "git clone failed — check repo URL, branch name, and VCS integration token"
checkout_pinned_commit /workspace/repo

# Report what is being planned before anything from the repository runs, so the
# apply can check out the same commit.
record_planned_commit() {
    local repo="$1" head code
    [[ "${CRUCIBLE_RUN_TYPE}" != apply* ]] || return 0
    head="$(git -C "${repo}" rev-parse HEAD)" || fail "cannot read the cloned commit"
    code="$(curl -s -o /dev/null -w '%{http_code}' -X POST \
        "${CRUCIBLE_API_URL}/api/v1/internal/runs/${CRUCIBLE_RUN_ID}/commit" \
        "${API_HEADERS[@]}" -d "{\"sha\":\"${head}\"}")" || code=000
    case "${code}" in
        204) log "planning commit ${head}" ;;
        # A server older than this runner image has no such endpoint.
        404)
            # Such a server also answers a confirmed Terragrunt destroy with an apply.
            [[ "${CRUCIBLE_TOOL}" != terragrunt || "${CRUCIBLE_RUN_TYPE}" != destroy ]] \
                || fail "Terragrunt destroy needs a newer Crucible server than this; upgrade the server"
            log "warn: server cannot record the planned commit" ;;
        *)   fail "cannot record the planned commit (HTTP ${code})" ;;
    esac
}
record_planned_commit /workspace/repo

WORKDIR="/workspace/repo/${CRUCIBLE_PROJECT_ROOT}"
[[ -d "${WORKDIR}" ]] || fail "project root '${CRUCIBLE_PROJECT_ROOT}' not found in repository (check stack project root setting)"
log "working directory: ${WORKDIR}"
cd "${WORKDIR}"

# ── Dispatch ──────────────────────────────────────────────────────────────────
dispatch_tool() {
case "${CRUCIBLE_TOOL}" in
    opentofu)    run_opentofu   ;;
    terraform)   run_terraform  ;;
    ansible)     run_ansible    ;;
    pulumi)      run_pulumi     ;;
    terragrunt)  run_terragrunt ;;
    *)           fail "unsupported tool: ${CRUCIBLE_TOOL}" ;;
esac

}

# A plain command preserves errexit inside the job. Never use if, || or && here.
supervise dispatch_tool

log "done"
