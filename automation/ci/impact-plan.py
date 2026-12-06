#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Compute an impact-driven GitHub Actions CI plan for a PR or event.

Uses `automation/ci/changed-packages.py --json --committed` to select only the
Go packages, OS-specific tests, portmap rows, and subsystem jobs actually
affected by a pull request, while preserving the full matrix for schedule,
workflow_dispatch, release/* branches, ci:full label, or global-impact edits
(go.mod, go.sum, .go-version, workflow-wide changes).
"""
from __future__ import annotations

import argparse
import json
import os
import re
import subprocess
import sys
from pathlib import Path

FULL_TRIGGER_FILES = {
    "go.mod",
    "go.sum",
    "go.work",
    "go.work.sum",
    ".go-version",
    ".node-version",
    "Makefile",
    ".github/workflows/ci.yml",
    "automation/ci/ci-tiers.txt",
    "automation/ci/ci-plan.sh",
    "automation/ci/impact-plan.py",
}

FULL_TRIGGER_PREFIXES = (
    "automation/make/",
    "automation/images/",
)

WINDOWS_PATTERNS = (
    re.compile(r"_windows(_test)?\.go$"),
    re.compile(r"^internal/crossspawn/"),
    re.compile(r"^internal/nativeplatform/"),
    re.compile(r"^internal/shellconfig/"),
    re.compile(r"^cmd/pig/"),
    re.compile(r"^docs/site/public/install\.ps1$"),
    re.compile(r"^automation/ci/install-windows-tools\.ps1$"),
)

MACOS_PATTERNS = (
    re.compile(r"_darwin(_test)?\.go$"),
    re.compile(r"^internal/nativeplatform/"),
    re.compile(r"^cmd/pig/"),
    re.compile(r"^docs/site/public/install\.sh$"),
)

SUBSYSTEM_RULES = {
    "run_durable": ("durable/",),
    "run_chord": ("chord/", "examples/chord-todo/"),
    "run_node_runtime": ("coding/extension/host/subprocess/", "extensions/sdk-ts/"),
    "run_node_loader": ("coding/extension/host/subprocess/runtime-node/", "extensions/sdk-ts/"),
    "run_android": ("cmd/pig/", "internal/codingagent/selfupdate", "automation/release/"),
    "run_toolchains": ("extensions/sdk/", "extensions/sdk-py/", "extensions/sdk-rs/", "extensions/sdk-lisp/", "extensions/sdk-ts/"),
}


def matches_any(path: str, patterns: tuple[re.Pattern[str], ...]) -> bool:
    return any(p.search(path) for p in patterns)


def git_changed_files(root: Path, base: str, head: str) -> list[str]:
    out = subprocess.check_output(
        ["git", "-C", str(root), "diff", "--name-only", f"{base}...{head}"],
        text=True,
    )
    return [line.strip() for line in out.splitlines() if line.strip()]


def run_changed_packages(root: Path, base: str) -> dict:
    script = root / "automation" / "ci" / "changed-packages.py"
    out = subprocess.check_output(
        [sys.executable, str(script), "--base", base, "--json", "--committed"],
        cwd=str(root),
        text=True,
    )
    return json.loads(out)


def shard_packages(pkgs: list[str], max_per_shard: int = 30) -> list[list[str]]:
    if not pkgs:
        return []
    ordered = sorted(set(pkgs))
    if len(ordered) <= max_per_shard:
        return [ordered]
    return [ordered[i : i + max_per_shard] for i in range(0, len(ordered), max_per_shard)]


def compute_plan(
    *,
    event: str,
    branch: str,
    changed_files: list[str],
    affected_packages: list[str],
    module_wide: bool = False,
    full_label: bool = False,
    max_per_shard: int = 30,
) -> dict:
    # Full fallback conditions
    full_reason = ""
    if event in ("schedule", "workflow_dispatch", "push", "merge_group"):
        full_reason = f"event={event}"
    elif branch.startswith("release/"):
        full_reason = f"branch={branch}"
    elif full_label:
        full_reason = "label=ci:full"
    elif module_wide:
        full_reason = "module-wide change"
    else:
        for f in changed_files:
            if f in FULL_TRIGGER_FILES or any(f.startswith(p) for p in FULL_TRIGGER_PREFIXES):
                full_reason = f"global file={f}"
                break

    if full_reason:
        return {
            "full": True,
            "full_reason": full_reason,
            "linux_pkgs": [],
            "linux_shards": [],
            "windows_pkgs": [],
            "macos_pkgs": [],
            "portmap_changed": True,
            "run_durable": True,
            "run_chord": True,
            "run_node_runtime": True,
            "run_node_loader": True,
            "run_android": True,
            "run_toolchains": True,
        }

    linux_pkgs = sorted(set(affected_packages))
    linux_shards = shard_packages(linux_pkgs, max_per_shard=max_per_shard)

    win_triggered = any(matches_any(f, WINDOWS_PATTERNS) for f in changed_files)
    mac_triggered = any(matches_any(f, MACOS_PATTERNS) for f in changed_files)

    windows_pkgs = linux_pkgs if win_triggered else []
    macos_pkgs = linux_pkgs if mac_triggered else []

    portmap_changed = bool(linux_pkgs) or any(
        f == "docs/parity/PORT_MAP.md" or f.startswith("test/parity/ledgers/portmap-")
        for f in changed_files
    )

    subsystems: dict[str, bool] = {}
    for key, prefixes in SUBSYSTEM_RULES.items():
        hit = any(f.startswith(prefixes) for f in changed_files) or any(
            any(pkg.startswith(p.rstrip("/")) or f"/{p.rstrip('/')}" in pkg for p in prefixes)
            for pkg in linux_pkgs
        )
        subsystems[key] = hit

    return {
        "full": False,
        "full_reason": "",
        "linux_pkgs": linux_pkgs,
        "linux_shards": linux_shards,
        "windows_pkgs": windows_pkgs,
        "macos_pkgs": macos_pkgs,
        "portmap_changed": portmap_changed,
        **subsystems,
    }


def format_github_output(plan: dict, portmap_packages_file: str = "") -> str:
    linux_matrix = [
        {"shard": f"impact-{i+1}", "packages": " ".join(shard)}
        for i, shard in enumerate(plan["linux_shards"])
    ]
    windows_matrix = (
        [{"shard": "impact-win", "packages": " ".join(plan["windows_pkgs"])}]
        if plan["windows_pkgs"]
        else []
    )
    macos_matrix = (
        [{"shard": "impact-mac", "packages": " ".join(plan["macos_pkgs"])}]
        if plan["macos_pkgs"]
        else []
    )
    lines = [
        f"full={'true' if plan['full'] else 'false'}",
        f"full-reason={plan['full_reason']}",
        f"linux-impact={json.dumps(linux_matrix, separators=(',', ':'))}",
        f"windows-impact={json.dumps(windows_matrix, separators=(',', ':'))}",
        f"macos-impact={json.dumps(macos_matrix, separators=(',', ':'))}",
        f"portmap-changed={'true' if plan['portmap_changed'] else 'false'}",
        f"portmap-packages-file={portmap_packages_file}",
        f"run-durable={'true' if plan['run_durable'] else 'false'}",
        f"run-chord={'true' if plan['run_chord'] else 'false'}",
        f"run-node-runtime={'true' if plan['run_node_runtime'] else 'false'}",
        f"run-node-loader={'true' if plan['run_node_loader'] else 'false'}",
        f"run-android={'true' if plan['run_android'] else 'false'}",
        f"run-toolchains={'true' if plan['run_toolchains'] else 'false'}",
    ]
    return "\n".join(lines) + "\n"


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--root", type=Path, default=Path("."))
    parser.add_argument("--base", required=True)
    parser.add_argument("--head", default="HEAD")
    parser.add_argument("--event", required=True)
    parser.add_argument("--branch", default="")
    parser.add_argument("--full-label", action="store_true")
    parser.add_argument("--max-per-shard", type=int, default=30)
    parser.add_argument("--portmap-packages-out", default="")
    parser.add_argument("--github-output", action="store_true")
    args = parser.parse_args(argv)

    root = args.root.resolve()
    changed_files = git_changed_files(root, args.base, args.head)
    cp = run_changed_packages(root, args.base)
    affected = cp.get("affected", [])
    module_wide = bool(cp.get("module_wide"))

    plan = compute_plan(
        event=args.event,
        branch=args.branch,
        changed_files=changed_files,
        affected_packages=affected,
        module_wide=module_wide,
        full_label=args.full_label,
        max_per_shard=args.max_per_shard,
    )

    if args.portmap_packages_out:
        out_path = Path(args.portmap_packages_out)
        out_path.parent.mkdir(parents=True, exist_ok=True)
        out_path.write_text("\n".join(plan["linux_pkgs"]) + ("\n" if plan["linux_pkgs"] else ""), encoding="utf-8")

    if args.github_output:
        sys.stdout.write(format_github_output(plan, args.portmap_packages_out))
    else:
        json.dump(plan, sys.stdout, indent=2)
        sys.stdout.write("\n")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
