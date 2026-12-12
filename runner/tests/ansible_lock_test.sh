#!/usr/bin/env bash
# Tests the hash-locked Ansible install (SEC-05, D-09): lock file format, the
# `ansible==` pin matching the Dockerfile ARG, and the hash-checked install flags.
# Run from the repo root: bash runner/tests/ansible_lock_test.sh
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
lock="${root}/runner/requirements-ansible.txt"
dockerfile="${root}/runner/Dockerfile"

fail() { echo "FAIL: $*"; exit 1; }

[ -s "${lock}" ] || fail "${lock} missing or empty"

pkgs=0
current=""
hashes=0
check_pkg() {
    if [ -n "${current}" ] && [ "${hashes}" -lt 1 ]; then
        fail "${current} has no --hash=sha256 line"
    fi
}
while IFS= read -r line; do
    case "${line}" in
        '' | '#'* | *[[:space:]]'#'*) continue ;;
        [[:space:]]*--hash=sha256:*)
            [[ "${line}" =~ ^[[:space:]]+--hash=sha256:[0-9a-f]{64}( \\)?$ ]] \
                || fail "malformed hash line: ${line}"
            hashes=$((hashes + 1))
            ;;
        *)
            [[ "${line}" =~ ^[a-z0-9][a-z0-9._-]*==[0-9][A-Za-z0-9._+-]*\ \\$ ]] \
                || fail "line is not 'name==version \\': ${line}"
            check_pkg
            current="${line%%==*}"
            hashes=0
            pkgs=$((pkgs + 1))
            ;;
    esac
done < "${lock}"
check_pkg
[ "${pkgs}" -ge 1 ] || fail "no packages in the lock"

lock_ansible="$(sed -n 's/^ansible==\([^ ]*\) \\$/\1/p' "${lock}")"
[ -n "${lock_ansible}" ] || fail "no ansible== pin in the lock"
arg_ansible="$(sed -n 's/^ARG ANSIBLE_VERSION=\(.*\)$/\1/p' "${dockerfile}")"
[ "${lock_ansible}" = "${arg_ansible}" ] \
    || fail "lock pins ansible ${lock_ansible} but Dockerfile ARG ANSIBLE_VERSION is ${arg_ansible}"

install="$(grep -n 'requirements-ansible.txt' "${dockerfile}" | grep -c . || true)"
[ "${install}" -ge 1 ] || fail "Dockerfile does not reference requirements-ansible.txt"
inst_block="$(sed -n '/^RUN pip3 install/,/requirements-ansible.txt/p' "${dockerfile}")"
case "${inst_block}" in *--require-hashes*) ;; *) fail "Dockerfile pip install lacks --require-hashes" ;; esac
case "${inst_block}" in *--only-binary=:all:*) ;; *) fail "Dockerfile pip install lacks --only-binary=:all:" ;; esac

echo "PASS"
