#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
#
# Fails when a Crucible binary links a github.com/docker/docker package that is
# not on the client-side allowlist.
#
# Why this exists: api/go.mod keeps github.com/docker/docker because porting to
# the moby client modules is out of scope. Every open docker/docker advisory is
# daemon-side (plugin install, container archive upload, docker cp races, Swarm
# overlay networks) and is fixed only in the Docker Engine release the operator
# runs, not in this module. What CI can enforce is that no daemon-side package
# is linked, which is what makes those advisories not_used for Crucible. This is
# the adapted form of "docker/docker is absent from the binaries".
#
# Allowlist (anchored, relative to github.com/docker/docker):
#   api, api/types, api/types/<any sub-path>, client, pkg/stdcopy
# Everything else (api/server, client/foo, clientx, daemon/..., ...) is DENIED.
#
# DEPS_FILE: read the package list from this file instead of running go list
# (used by the negative test with a planted daemon-side package).
set -euo pipefail

prefix="github.com/docker/docker"

if [ -n "${DEPS_FILE:-}" ]; then
  deps=$(cat "$DEPS_FILE")
else
  root=$(git rev-parse --show-toplevel)
  deps=$(go -C "$root/api" list -deps ./cmd/crucible-iap ./cmd/crucible-agent ./cmd/crucible)
fi

allowed=0
denied=0
while IFS= read -r pkg; do
  case "$pkg" in
    "$prefix" | "$prefix"/*) ;;
    *) continue ;;
  esac
  rel=${pkg#"$prefix"}
  rel=${rel#/}
  case "$rel" in
    api | api/types | api/types/* | client | pkg/stdcopy)
      echo "ALLOWED $pkg"
      allowed=$((allowed + 1))
      ;;
    *)
      echo "DENIED  $pkg"
      denied=$((denied + 1))
      ;;
  esac
done < <(printf '%s\n' "$deps" | sort -u)

echo "allowed=$allowed denied=$denied"
[ "$denied" -eq 0 ]
