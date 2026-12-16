#!/usr/bin/env python3
"""List first-party image and release-asset references in the Markdown docs."""

import re
import sys
from pathlib import Path


ROOT = Path(__file__).resolve().parent.parent
DOCS = [ROOT / "README.md", *sorted((ROOT / "docs").rglob("*.md"))]
IMAGE_RE = re.compile(
    r"(?:"
    r"ghcr\.io/(?:forged-in-feathers-technology|ponack)/"
    r"(?:crucible-iap-api|crucible-iap-ui|crucible-iap-runner|crucible-agent)"
    r"(?::[A-Za-z0-9._-]+|@sha256:[a-f0-9]{64})?"
    r"|rustfs/rustfs@sha256:[a-f0-9]{64}"
    r"|coollabsio/minio:RELEASE[.-][A-Za-z0-9T.-]+"
    r")"
)
RELEASE_URL_RE = re.compile(
    r"https://github\.com/Forged-in-Feathers-Technology/crucible-iap/"
    r"releases/(?:latest/download|download/[^/]+)/[A-Za-z0-9._-]+"
)
RAW_URL_RE = re.compile(
    r"https://raw\.githubusercontent\.com/Forged-in-Feathers-Technology/"
    r"crucible-iap/v[0-9]+\.[0-9]+\.[0-9]+/[A-Za-z0-9._/-]+"
)
VERSION_RE = re.compile(r"\bVERSION=(v[0-9]+\.[0-9]+\.[0-9]+)\b")
ASSETS = (
    "crucible_linux_amd64",
    "crucible_linux_arm64",
    "crucible_darwin_amd64",
    "crucible_darwin_arm64",
    "checksums.txt",
    "checksums.txt.sigstore.json",
    "crucible-iap-api-sbom.cdx.json",
    "crucible-iap-ui-sbom.cdx.json",
    "crucible-iap-runner-sbom.cdx.json",
    "crucible-agent-sbom.cdx.json",
)
PUBLISHED_IMAGES = (
    "crucible-iap-api",
    "crucible-iap-ui",
    "crucible-iap-runner",
    "crucible-agent",
)
OBJECT_STORE_IMAGES = (
    "rustfs/rustfs@sha256:69bd3c4d8d79b74723bfd68c9fbd9085155d4d4b44a5a136d87502f3075cc68c",
    "coollabsio/minio:RELEASE.2025-10-15T17-29-55Z",
)


def main() -> int:
    if len(sys.argv) != 3 or sys.argv[1] not in {"images", "urls"}:
        print(f"usage: {sys.argv[0]} images|urls vX.Y.Z", file=sys.stderr)
        return 2
    mode, tag = sys.argv[1:]
    if not re.fullmatch(r"v[0-9]+\.[0-9]+\.[0-9]+", tag):
        print("release tag must look like vX.Y.Z", file=sys.stderr)
        return 2

    contents = [path.read_text(errors="replace") for path in DOCS]
    found: set[str] = set()
    if mode == "images":
        for text in contents:
            for match in IMAGE_RE.findall(text):
                image = match.rstrip(".,;)")
                if "@sha256:" not in image and ":" not in image.rsplit("/", 1)[-1]:
                    image += ":latest"
                found.add(image)
        version = tag.removeprefix("v")
        for name in PUBLISHED_IMAGES:
            base = f"ghcr.io/forged-in-feathers-technology/{name}"
            found.add(f"{base}:{version}")
            found.add(f"{base}:latest")
        found.update(OBJECT_STORE_IMAGES)
    else:
        doc_versions: set[str] = set()
        for text in contents:
            for match in RELEASE_URL_RE.findall(text):
                url = match.rstrip(".,;)")
                url = url.replace("$VERSION", tag)
                found.add(url)
            for match in RAW_URL_RE.findall(text):
                found.add(match.rstrip(".,;)"))
            doc_versions.update(VERSION_RE.findall(text))
        base = f"https://github.com/Forged-in-Feathers-Technology/crucible-iap/releases/download/{tag}/"
        found.update(base + asset for asset in ASSETS)
        for doc_tag in doc_versions:
            doc_base = (
                "https://github.com/Forged-in-Feathers-Technology/crucible-iap/"
                f"releases/download/{doc_tag}/"
            )
            found.update(doc_base + asset for asset in ASSETS[:6])
    for item in sorted(found):
        print(item)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
