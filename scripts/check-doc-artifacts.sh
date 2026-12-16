#!/usr/bin/env bash
# Resolve Crucible images and direct release downloads named in Markdown docs.
set -euo pipefail

usage() {
  echo "usage: $0 [--list|--pre-release] vX.Y.Z" >&2
  exit 2
}
list_only=false
pre_release=false
case ${1:-} in
  --list) list_only=true; shift ;;
  --pre-release) pre_release=true; shift ;;
esac
[[ $# == 1 ]] || usage
tag=$1
[[ $tag =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || usage
here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
images=$(python3 "$here/check-doc-artifacts.py" images "$tag")
urls=$(python3 "$here/check-doc-artifacts.py" urls "$tag")

if $list_only; then
  printf 'Images to verify:\n%s\nDownload URLs to verify:\n%s\n' "$images" "$urls"
  exit 0
fi

command -v docker >/dev/null || { echo "docker is required" >&2; exit 2; }
command -v curl >/dev/null || { echo "curl is required" >&2; exit 2; }

while IFS= read -r image; do
  [[ -n $image ]] || continue
  echo "Checking image $image"
  docker manifest inspect "$image" >/dev/null
done <<<"$images"

while IFS= read -r url; do
  [[ -n $url ]] || continue
  if $pre_release && [[ $url == *"/releases/latest/download/"* || $url == *"/releases/download/$tag/"* ]]; then
    asset=${url##*/}
    if [[ ! -f "dist/$asset" && ! -f "sboms/$asset" ]]; then
      echo "documented release asset is missing from the candidate release: $asset" >&2
      exit 1
    fi
    echo "Checking candidate release asset $asset"
    continue
  fi
  echo "Checking download $url"
  curl --fail --silent --show-error --location --head --retry 3 --retry-all-errors "$url" >/dev/null
done <<<"$urls"

if $pre_release; then
  echo "documented images and candidate release assets resolve for $tag"
  exit 0
fi
echo "documentation image and release-download references resolve for $tag"
