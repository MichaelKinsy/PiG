#!/usr/bin/env python3
r"""Generate a Pig self-update manifest from a release directory.

Host the output on any static site (GitHub Pages, S3, a marketplace) and point
Pig at it with PIG_UPDATE_URL.

The exact bytes this emits must be signed before publication. The manifest
matches what pig's self-update reads (internal/codingagent D39):

    {"version": "<v>", "packageName": "@pi-in-go/pig", "notes": "...",
     "binaries": {"<goos>/<goarch>": {"url": "<base>/<file>", "sha256": "<hex>"}}}

With --dir, binaries are matched by the naming pig-<goos>-<goarch> (and
pig-<goos>-<goarch>.exe on Windows). With --sha256sums, each entry points at
the release archive pig-<version>-<goos>-<goarch>.tar.gz (.zip on Windows)
and takes its digest from the release SHA256SUMS; pig verifies the archive and
installs the pig executable inside it.

Usage:
    gen-update-manifest.py --version 0.2.0 --base-url https://ORG.github.io/pig \\
        --dir ./release-binaries [--notes "See the changelog."] > update.json
    gen-update-manifest.py --version 0.2.1 \\
        --base-url https://github.com/OWNER/PiG/releases/download/v0.2.1 \\
        --sha256sums release/SHA256SUMS > update.json
"""
from __future__ import annotations

import argparse
import hashlib
import ipaddress
import json
import re
import sys
from pathlib import Path
from urllib.parse import urlparse

import pig_package

# GOOS/GOARCH releases produced for stock Pig.
PLATFORMS = [
    ("android", "arm64"),
    ("linux", "amd64"),
    ("linux", "arm64"),
    ("darwin", "amd64"),
    ("darwin", "arm64"),
    ("windows", "amd64"),
]

_VERSION_RE = re.compile(
    r"^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)"
    r"(?:-([0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*))?"
    r"(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?$"
)
_PACKAGE_RE = re.compile(r"^(?:@[a-z0-9][a-z0-9._-]*/)?[a-z0-9][a-z0-9._-]*$")


def _valid_version(version: str) -> bool:
    match = _VERSION_RE.fullmatch(version)
    if match is None:
        return False
    prerelease = match.group(4)
    if prerelease is None:
        return True
    return all(
        not (identifier.isdigit() and len(identifier) > 1 and identifier.startswith("0"))
        for identifier in prerelease.split(".")
    )


def _valid_base_url(raw: str, *, allow_loopback_http: bool) -> bool:
    parsed = urlparse(raw)
    if not parsed.hostname or parsed.username or parsed.password or parsed.query or parsed.fragment:
        return False
    if parsed.scheme == "https":
        return True
    if parsed.scheme != "http" or not allow_loopback_http:
        return False
    if parsed.hostname.lower() == "localhost":
        return True
    try:
        return ipaddress.ip_address(parsed.hostname).is_loopback
    except ValueError:
        return False


# Release archives a standalone pig can update itself from.
ARCHIVE_PLATFORMS = [
    ("android", "arm64"),
    ("linux", "amd64"),
    ("linux", "arm64"),
    ("darwin", "amd64"),
    ("darwin", "arm64"),
    ("windows", "amd64"),
]

_SUM_RE = re.compile(r"^([0-9a-f]{64})  (?:\./)?([^/\s]+)$")


def _read_sha256sums(path: Path) -> dict[str, str] | None:
    sums: dict[str, str] = {}
    for line in path.read_text(encoding="utf-8").splitlines():
        if not line.strip():
            continue
        match = _SUM_RE.fullmatch(line)
        if match is None:
            continue
        digest, name = match.groups()
        if name in sums:
            return None
        sums[name] = digest
    return sums


def _binary_name(goos: str, goarch: str) -> str:
    name = f"pig-{goos}-{goarch}"
    return f"{name}.exe" if goos == "windows" else name


def main() -> int:
    """Validate release inputs and write the current manifest shape to stdout."""
    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument("--version", required=True, help="release version, e.g. 0.2.0")
    ap.add_argument("--base-url", required=True, help="URL the binaries are served from (no trailing slash)")
    source = ap.add_mutually_exclusive_group(required=True)
    source.add_argument("--dir", type=Path, help="directory containing the pig-<os>-<arch> binaries")
    source.add_argument("--sha256sums", type=Path, help="release SHA256SUMS naming the pig-<version>-<os>-<arch>.tar.gz archives")
    ap.add_argument(
        "--package-name",
        default=pig_package.package_name(),
        help="signed package-manager release identity (default: PackageName in internal/codingagent/paths.go)",
    )
    ap.add_argument(
        "--allow-loopback-http",
        action="store_true",
        help="allow HTTP binary URLs only when the base host is loopback",
    )
    ap.add_argument("--notes", default="", help="optional release note shown in the update banner")
    args = ap.parse_args()

    if not _valid_version(args.version):
        print(f"invalid version: {args.version!r}", file=sys.stderr)
        return 2
    if not _PACKAGE_RE.fullmatch(args.package_name):
        print(f"invalid package name: {args.package_name!r}", file=sys.stderr)
        return 2
    if not _valid_base_url(
        args.base_url,
        allow_loopback_http=args.allow_loopback_http,
    ):
        print("base URL must use HTTPS; loopback HTTP requires --allow-loopback-http", file=sys.stderr)
        return 2
    base = args.base_url.rstrip("/")

    binaries: dict[str, dict[str, str]] = {}
    if args.sha256sums is not None:
        sums = _read_sha256sums(args.sha256sums)
        if sums is None:
            print(f"{args.sha256sums} is not a SHA256SUMS file with one entry per name", file=sys.stderr)
            return 1
        for goos, goarch in ARCHIVE_PLATFORMS:
            suffix = ".zip" if goos == "windows" else ".tar.gz"
            name = f"pig-{args.version}-{goos}-{goarch}{suffix}"
            if name not in sums:
                print(f"{args.sha256sums} has no entry for {name}", file=sys.stderr)
                return 1
            binaries[f"{goos}/{goarch}"] = {"url": f"{base}/{name}", "sha256": sums[name]}
    else:
        for goos, goarch in PLATFORMS:
            path = args.dir / _binary_name(goos, goarch)
            if not path.is_file():
                continue
            digest = hashlib.sha256(path.read_bytes()).hexdigest()
            binaries[f"{goos}/{goarch}"] = {"url": f"{base}/{path.name}", "sha256": digest}

    if not binaries:
        print(f"no pig-<os>-<arch> binaries found in {args.dir}", file=sys.stderr)
        return 1

    manifest: dict[str, object] = {
        "version": args.version,
        "packageName": args.package_name,
        "binaries": binaries,
    }
    if args.notes.strip():
        manifest["notes"] = args.notes.strip()
    json.dump(manifest, sys.stdout, indent=2, sort_keys=True)
    sys.stdout.write("\n")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
