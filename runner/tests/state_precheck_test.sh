#!/usr/bin/env bash
# Tests check_state_backend() from runner/entrypoint.sh against a fake state API.
# Run from the repo root: bash runner/tests/state_precheck_test.sh
# Needs bash, curl, jq and python3.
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

# Fake API: answers by path.
python3 -I - "${work}/port" >/dev/null 2>&1 <<'PY' &
import json, sys
from http.server import BaseHTTPRequestHandler, HTTPServer

# A state-like document well over the pre-check's 65536-byte bound (CR-01).
BIG = json.dumps({"version": 4, "serial": 9, "resources": [],
                  "pad": "x" * 70000}).encode()

class H(BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path == "/big-chunked":
            # Mirrors the real API: Echo c.Blob sets no Content-Length, so Go's
            # net/http chunks any state over 2 KiB.
            self.protocol_version = "HTTP/1.1"
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Transfer-Encoding", "chunked")
            self.send_header("Connection", "close")
            self.end_headers()
            for i in range(0, len(BIG), 4096):
                chunk = BIG[i:i + 4096]
                self.wfile.write(b"%x\r\n" % len(chunk) + chunk + b"\r\n")
            self.wfile.write(b"0\r\n\r\n")
            return
        if self.path == "/big":
            body = BIG
            self.send_response(200)
        elif self.path == "/big-auth":
            body = BIG
            self.send_response(401)
        elif self.path == "/missing":
            body = json.dumps({"error": "state missing: stack has 2 recorded versions, "
                               "last serial 7 at 2026-01-02T03:04:05Z; see https://example.test/restore"}).encode()
            self.send_response(409); self.send_header("Content-Type", "application/json")
        elif self.path == "/garbled":
            body = b"not json at all"
            self.send_response(409); self.send_header("Content-Type", "text/plain")
        elif self.path == "/new":
            self.send_response(204); body = b""
        elif self.path == "/auth":
            body = b"unauthorized"
            self.send_response(401)
        else:
            body = b"nope"
            self.send_response(404)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)
    def log_message(self, *a):
        pass

srv = HTTPServer(("127.0.0.1", 0), H)
open(sys.argv[1], "w").write(str(srv.server_address[1]))
srv.serve_forever()
PY
server_pid=$!

for _ in $(seq 1 50); do
    [[ -s "${work}/port" ]] && break
    sleep 0.1
done
[[ -s "${work}/port" ]] || { echo "FAIL: fake server did not start"; exit 1; }
port="$(cat "${work}/port")"

# A port that was bound and then closed, for the unreachable case.
closed_port="$(python3 -I -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1]); s.close()')"

# Load only the function under test, with stub log/fail.
log()  { echo "[log] $*"; }
fail() { echo "[fail] $*"; exit 1; }
eval "$(sed -n '/^check_state_backend() {/,/^}/p' "${entry}")"
declare -F check_state_backend >/dev/null || { echo "FAIL: check_state_backend not found in entrypoint.sh"; exit 1; }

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

# run_case <name> <address> <want-exit> <want-output-substring>
run_case() {
    local name="$1" addr="$2" want_rc="$3" want_out="$4" out rc=0
    out="$(
        export TF_HTTP_ADDRESS="${addr}" TF_HTTP_USERNAME=stack TF_HTTP_PASSWORD=secret
        check_state_backend 2>&1
    )" || rc=$?
    assert_case "${name}" "${rc}" "${want_rc}" "${want_out}" "${out}"
}

# stub_case <name> <stub-code> <stub-rc> <want-exit> <want-output-substring>
# Replaces curl with a function that prints <stub-code> and returns <stub-rc>,
# to pin the curl exit statuses a fake server cannot produce on demand.
stub_case() {
    local name="$1" stub_code="$2" stub_rc="$3" want_rc="$4" want_out="$5" out rc=0
    out="$(
        export TF_HTTP_ADDRESS="http://stub.invalid/state" TF_HTTP_USERNAME=stack TF_HTTP_PASSWORD=secret
        curl() { printf '%s' "${stub_code}"; return "${stub_rc}"; }
        check_state_backend 2>&1
    )" || rc=$?
    assert_case "${name}" "${rc}" "${want_rc}" "${want_out}" "${out}"
}

base="http://127.0.0.1:${port}"
run_case "409 json error"  "${base}/missing" 1 "state missing: stack has 2 recorded versions"
run_case "409 plain body"  "${base}/garbled" 1 "state missing (HTTP 409)"
run_case "409 fallback URL" "${base}/garbled" 1 "#restore-missing-state"
run_case "204 new stack"   "${base}/new"     0 "state backend: ok (204)"
run_case "401 auth failed" "${base}/auth"    1 "auth failed"
run_case "closed port"     "http://127.0.0.1:${closed_port}/x" 1 "unreachable"
run_case "200 large state, Content-Length" "${base}/big"         0 "state backend: ok (200)"
run_case "200 large state, chunked"        "${base}/big-chunked" 0 "state backend: ok (200)"
run_case "401 large body"                  "${base}/big-auth"    1 "auth failed"
stub_case "exit 28 after status 200"  200 28 1 "(curl exit 28)"
stub_case "exit 63 without a status"  000 63 1 "(curl exit 63)"

if [[ "${failures}" -ne 0 ]]; then
    echo "${failures} case(s) failed"
    exit 1
fi
echo "PASS"
