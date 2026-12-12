#!/usr/bin/env bash
# Tests the provider cache key guard in runner/entrypoint.sh (SEC-08): a hostile
# list response must not write outside the cache dir, and save must only upload
# plain relative keys. Uses a fake API; checks that the shell pattern equals the
# Go pattern in api/internal/storage/storage.go.
# Run from the repo root: bash runner/tests/provider_cache_guard_test.sh
# Needs bash, curl, jq, find and python3.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
entry="${root}/runner/entrypoint.sh"
work="$(mktemp -d)"
server_pid=""
cleanup() {
    [[ -n "${server_pid}" ]] && kill "${server_pid}" 2>/dev/null || true
    rm -rf "${work}"
}
trap cleanup EXIT

GOOD="ok.example/ns/t/1.0.0/linux_amd64/terraform-provider-t_v1.0.0"

# Fake API: the list returns hostile keys plus one good key. Every other GET
# answers 200 "evil", so a runner that fetched a hostile key would write it.
# PUT paths are appended to puts.log.
python3 -I - "${work}/port" "${work}/puts.log" "${work}/gets.log" "${GOOD}" >/dev/null 2>&1 <<'PY' &
import json, sys
from http.server import BaseHTTPRequestHandler, HTTPServer

port_file, puts_log, gets_log, good = sys.argv[1:5]
PREFIX = "/api/v1/internal/provider-cache"

class H(BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path.startswith(PREFIX + "?"):
            body = json.dumps({"keys": ["../escape", "a/../../escape2", "/abs", good,
                                        "has space/x", "a//b"]}).encode()
        elif self.path == PREFIX + "/" + good:
            open(gets_log, "a").write(self.path + "\n")
            body = b"good-provider-bytes"
        else:
            open(gets_log, "a").write(self.path + "\n")
            body = b"evil"
        self.send_response(200)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)
    def do_PUT(self):
        n = int(self.headers.get("Content-Length", "0"))
        self.rfile.read(n)
        open(puts_log, "a").write(self.path + "\n")
        self.send_response(204)
        self.send_header("Content-Length", "0")
        self.end_headers()
    def log_message(self, *a):
        pass

srv = HTTPServer(("127.0.0.1", 0), H)
open(port_file, "w").write(str(srv.server_address[1]))
srv.serve_forever()
PY
server_pid=$!

for _ in $(seq 1 50); do
    [[ -s "${work}/port" ]] && break
    sleep 0.1
done
[[ -s "${work}/port" ]] || { echo "FAIL: fake server did not start"; exit 1; }
port="$(cat "${work}/port")"

log()  { echo "[log] $*"; }
fail() { echo "[fail] $*"; exit 1; }

# Load only what is under test: the pattern, the guard and the two functions.
eval "$(grep -m1 '^CACHE_SEG_RE=' "${entry}")"
for fn in cache_key_ok restore_provider_cache save_provider_cache; do
    eval "$(sed -n "/^${fn}() {/,/^}/p" "${entry}")"
    declare -F "${fn}" >/dev/null || { echo "FAIL: ${fn} not found in entrypoint.sh"; exit 1; }
done
[[ -n "${CACHE_SEG_RE:-}" ]] || { echo "FAIL: CACHE_SEG_RE not found in entrypoint.sh"; exit 1; }

failures=0
check() { # check <name> <ok|bad> <key>
    local name="$1" want="$2" key="$3" got=bad
    if cache_key_ok "${key}"; then got=ok; fi
    if [[ "${got}" == "${want}" ]]; then
        echo "ok   ${name}"
    else
        echo "FAIL ${name}: cache_key_ok said ${got}, want ${want}"
        failures=$((failures + 1))
    fi
}

check "real tofu path"        ok  "registry.opentofu.org/hashicorp/null/3.2.3/linux_amd64/terraform-provider-null_v3.2.3"
check "host port and +build"  ok  "registry.example.com:8443/acme/foo/1.0.0+build.1/linux_amd64/terraform-provider-foo_v1.0.0+build.1"
check "at and tilde"          ok  "h/n@x/t~1/1.0.0/linux_amd64/p"
check "dotdot first"          bad "../x"
check "dotdot middle"         bad "a/../b"
check "dot segment"           bad "./a"
check "absolute"              bad "/abs"
check "empty segment"         bad "a//b"
check "trailing slash"        bad "a/b/"
check "backslash"             bad 'a\b'
check "percent"               bad "a%2fb"
check "space"                 bad "a b"
check "newline"               bad $'a\nb'
check "empty"                 bad ""
check "1024 bytes"            ok  "$(printf 'a%.0s' $(seq 1 1024))"
check "1025 bytes"            bad "$(printf 'a%.0s' $(seq 1 1025))"

# Drift guard: the Go and shell patterns must be identical.
go_re="$(grep -m1 'cacheSegRE = regexp.MustCompile' "${root}/api/internal/storage/storage.go" | sed -n 's/.*MustCompile(`\(.*\)`).*/\1/p')"
if [[ -n "${go_re}" && "${go_re}" == "${CACHE_SEG_RE}" ]]; then
    echo "ok   Go and shell patterns match"
else
    echo "FAIL pattern drift: go='${go_re}' shell='${CACHE_SEG_RE}'"
    failures=$((failures + 1))
fi

export CRUCIBLE_API_URL="http://127.0.0.1:${port}" CRUCIBLE_JOB_TOKEN=tok
PROVIDER_CACHE_DIR="${work}/ws/.provider-cache"
mkdir -p "${work}/ws"

# Not in a command substitution: restore leaves its key list in a variable that save reuses.
restore_provider_cache >"${work}/restore.out" 2>&1 || { echo "FAIL restore exited non-zero"; failures=$((failures + 1)); }
out="$(cat "${work}/restore.out")"
if [[ "$(cat "${PROVIDER_CACHE_DIR}/${GOOD}" 2>/dev/null)" == "good-provider-bytes" ]]; then
    echo "ok   restore wrote the good key"
else
    echo "FAIL restore did not write the good key"; failures=$((failures + 1))
fi
# Only the good file may exist anywhere under the work dir (besides the helper files).
extra="$(find "${work}/ws" -type f ! -path "${PROVIDER_CACHE_DIR}/${GOOD}")"
if [[ -z "${extra}" ]]; then
    echo "ok   no file escaped or was written for a bad key"
else
    echo "FAIL unexpected files after restore: ${extra}"; failures=$((failures + 1))
fi
if [[ ! -e "${work}/ws/escape" && ! -e "${work}/ws/escape2" && ! -e "${work}/escape" ]]; then
    echo "ok   no escape file"
else
    echo "FAIL an escape file exists"; failures=$((failures + 1))
fi
if grep -Eq 'escape|abs|has space' "${work}/gets.log" 2>/dev/null; then
    echo "FAIL restore requested a hostile key: $(cat "${work}/gets.log")"; failures=$((failures + 1))
else
    echo "ok   restore never requested a hostile key"
fi
if grep -q 'escape' <<< "${out}"; then
    echo "FAIL restore warning echoed a raw key: ${out}"; failures=$((failures + 1))
elif grep -q 'warn' <<< "${out}"; then
    echo "ok   restore warned without echoing the raw key"
else
    echo "FAIL restore printed no warning for skipped keys: ${out}"; failures=$((failures + 1))
fi

# Save: a new valid file is uploaded; files with invalid keys are not.
NEW="new.example/ns/t/2.0.0/linux_amd64/terraform-provider-t_v2.0.0"
mkdir -p "${PROVIDER_CACHE_DIR}/new.example/ns/t/2.0.0/linux_amd64"
echo new > "${PROVIDER_CACHE_DIR}/${NEW}"
echo bad > "${PROVIDER_CACHE_DIR}/bad name"
mkdir -p "${PROVIDER_CACHE_DIR}/dir with space"
echo bad > "${PROVIDER_CACHE_DIR}/dir with space/f"
echo bad > "${PROVIDER_CACHE_DIR}/pct%2fx"
save_provider_cache >/dev/null 2>&1 || { echo "FAIL save exited non-zero"; failures=$((failures + 1)); }
want="/api/v1/internal/provider-cache/${NEW}"
if [[ "$(cat "${work}/puts.log" 2>/dev/null)" == "${want}" ]]; then
    echo "ok   save uploaded only the valid new key"
else
    echo "FAIL save PUTs: $(cat "${work}/puts.log" 2>/dev/null || echo none) (want only ${want})"
    failures=$((failures + 1))
fi

if [[ "${failures}" -ne 0 ]]; then
    echo "${failures} failure(s)"
    echo FAIL
    exit 1
fi
echo PASS
