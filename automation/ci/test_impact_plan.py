#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
import importlib.util
import json
from pathlib import Path
import unittest

SPEC = importlib.util.spec_from_file_location("impact_plan", Path(__file__).with_name("impact-plan.py"))
impact_plan = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(impact_plan)


class ImpactPlanTest(unittest.TestCase):
    def test_small_linux_only_pr_skips_windows_macos_and_unrelated_subsystems(self):
        plan = impact_plan.compute_plan(
            event="pull_request",
            branch="feat/ai-tweak",
            changed_files=["ai/models.go"],
            affected_packages=["github.com/Pi-in-Go/PiG/ai", "github.com/Pi-in-Go/PiG/coding"],
        )
        self.assertFalse(plan["full"])
        self.assertEqual(len(plan["linux_shards"]), 1)
        self.assertEqual(plan["windows_pkgs"], [])
        self.assertEqual(plan["macos_pkgs"], [])
        self.assertTrue(plan["portmap_changed"])
        self.assertFalse(plan["run_durable"])
        self.assertFalse(plan["run_chord"])
        self.assertFalse(plan["run_node_runtime"])
        self.assertFalse(plan["run_android"])
        self.assertFalse(plan["run_toolchains"])

    def test_windows_file_triggers_only_windows_os_target(self):
        plan = impact_plan.compute_plan(
            event="pull_request",
            branch="fix/win-spawn",
            changed_files=["internal/crossspawn/windows_plan.go"],
            affected_packages=["github.com/Pi-in-Go/PiG/internal/crossspawn"],
        )
        self.assertFalse(plan["full"])
        self.assertEqual(plan["windows_pkgs"], ["github.com/Pi-in-Go/PiG/internal/crossspawn"])
        self.assertEqual(plan["macos_pkgs"], [])

    def test_darwin_file_triggers_only_macos_os_target(self):
        plan = impact_plan.compute_plan(
            event="pull_request",
            branch="fix/mac-clip",
            changed_files=["internal/nativeplatform/clipboard_darwin.go"],
            affected_packages=["github.com/Pi-in-Go/PiG/internal/nativeplatform"],
        )
        self.assertFalse(plan["full"])
        self.assertEqual(plan["macos_pkgs"], ["github.com/Pi-in-Go/PiG/internal/nativeplatform"])
        self.assertEqual(plan["windows_pkgs"], ["github.com/Pi-in-Go/PiG/internal/nativeplatform"])

    def test_auto_shards_when_exceeding_30_packages(self):
        pkgs = [f"github.com/Pi-in-Go/PiG/pkg{i:02d}" for i in range(65)]
        plan = impact_plan.compute_plan(
            event="pull_request",
            branch="feat/wide",
            changed_files=["agent/loop.go"],
            affected_packages=pkgs,
        )
        self.assertEqual([len(s) for s in plan["linux_shards"]], [30, 30, 5])

    def test_full_fallback_triggers(self):
        for kwargs in [
            {"event": "schedule", "branch": "main", "changed_files": ["ai/models.go"], "affected_packages": ["ai"]},
            {"event": "workflow_dispatch", "branch": "main", "changed_files": ["ai/models.go"], "affected_packages": ["ai"]},
            {"event": "pull_request", "branch": "release/0.9.5", "changed_files": ["ai/models.go"], "affected_packages": ["ai"]},
            {"event": "pull_request", "branch": "feat/x", "changed_files": ["ai/models.go"], "affected_packages": ["ai"], "full_label": True},
            {"event": "pull_request", "branch": "feat/x", "changed_files": ["go.mod"], "affected_packages": ["ai"]},
            {"event": "pull_request", "branch": "feat/x", "changed_files": ["ai/models.go"], "affected_packages": ["ai"], "module_wide": True},
        ]:
            plan = impact_plan.compute_plan(**kwargs)
            self.assertTrue(plan["full"], f"expected full=True for {kwargs}")

    def test_github_output_formatting(self):
        plan = impact_plan.compute_plan(
            event="pull_request",
            branch="feat/durable",
            changed_files=["durable/harness/view.go"],
            affected_packages=["github.com/Pi-in-Go/PiG/durable/harness"],
        )
        out = impact_plan.format_github_output(plan, "build/portmap-pkgs.txt")
        kv = dict(line.split("=", 1) for line in out.strip().splitlines())
        self.assertEqual(kv["full"], "false")
        self.assertEqual(kv["run-durable"], "true")
        self.assertEqual(kv["run-chord"], "false")
        self.assertEqual(kv["portmap-changed"], "true")
        self.assertEqual(kv["windows-impact"], "[]")
        self.assertEqual(len(json.loads(kv["linux-impact"])), 1)


if __name__ == "__main__":
    unittest.main()
