"""Unit tests for the weekly PR-gated Multica upstream sync orchestrator."""

from __future__ import annotations

import json
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest import mock

from scripts.ops import oss_multica_upstream_sync as sync_module

FORK_SHA = "1" * 40
UPSTREAM_SHA = "2" * 40
CANDIDATE = "3" * 40
FIXED_SHA = "4" * 40
PR_URL = "https://github.com/Git-on-my-level/multica/pull/109"


class FakeRunner:
    def __init__(self, handler=None):
        self.handler = handler or (lambda args, cwd: sync_module.Result(0))
        self.calls: list[list[str]] = []

    def __call__(self, args, cwd=None, check=True):
        args = list(args)
        self.calls.append(args)
        result = self.handler(args, cwd)
        if check and result.returncode:
            raise sync_module.SyncError(f"fake command failed: {args[0]}")
        return result


def ci_run(sha=CANDIDATE, status="completed", conclusion="success", branch="sync/upstream-20261209-020000"):
    return {
        "databaseId": 500,
        "url": f"https://github.com/Git-on-my-level/multica/actions/runs/{sha[:8]}",
        "headBranch": branch,
        "headSha": sha,
        "status": status,
        "conclusion": conclusion,
        "event": "pull_request",
    }


def make_sync(tmp_path: Path, runner: FakeRunner, *, create_fork_tests: bool = True, **overrides):
    receipt = sync_module.Receipt("20261209-020000", "sync/upstream-20261209-020000")
    config = sync_module.Config(
        state_root=tmp_path / "state",
        ci_timeout_seconds=0,
        ci_poll_seconds=0,
        delegation_backoff_seconds=0,
        **overrides,
    )
    engine = sync_module.MulticaUpstreamSync(
        config, receipt, runner=runner, sleeper=lambda _: None, monotonic=lambda: 0,
    )
    receipt.fork_main_sha = FORK_SHA
    receipt.upstream_sha = UPSTREAM_SHA
    if create_fork_tests:
        for rel in sync_module.LOCAL_FORK_TESTS:
            path = engine.candidate / rel
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_text("#!/bin/sh\nexit 0\n", encoding="utf-8")
    return engine


class MulticaUpstreamSyncTest(unittest.TestCase):
    def test_unchanged_upstream_opens_no_pr_and_pushes_nothing(self):
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)

            def handle(args, cwd):
                if args[:3] == ["git", "rev-parse", "refs/remotes/upstream/main"]:
                    return sync_module.Result(0, UPSTREAM_SHA + "\n")
                if args[:3] == ["git", "rev-parse", "refs/remotes/fork/main"]:
                    return sync_module.Result(0, FORK_SHA + "\n")
                if args[:3] == ["git", "rev-list", "--left-right"]:
                    return sync_module.Result(0, "20\t0\n")
                if args[:3] == ["git", "rev-parse", "--verify"]:
                    return sync_module.Result(1)
                if args[:3] == ["git", "merge-base", "--is-ancestor"]:
                    return sync_module.Result(0)
                if args[:2] == ["git", "merge"]:
                    raise AssertionError("merge should not run when already up to date")
                return sync_module.Result(0)

            runner = FakeRunner(handle)
            engine = make_sync(tmp, runner)
            engine.run()

            self.assertEqual(engine.receipt.status, "unchanged")
            self.assertIsNone(engine.receipt.pr_url)
            self.assertFalse(any(call[:2] == ["git", "push"] for call in runner.calls))
            self.assertFalse(any(call[:2] == ["gh", "pr"] for call in runner.calls))

    def test_delegation_command_strips_git_credentials_and_passes_model_flags(self):
        with tempfile.TemporaryDirectory() as td:
            engine = make_sync(
                Path(td), FakeRunner(),
                provider="zai-coding-plan", model="glm-5.3", max_turns=500,
            )
            cmd = engine.delegation_command("resolve merge", yolo=True)
            self.assertEqual(cmd[:11], [
                "env", "-u", "SSH_AUTH_SOCK", "-u", "GIT_ASKPASS", "-u", "SSH_ASKPASS",
                "-u", "GH_TOKEN", "-u", "GITHUB_TOKEN",
            ])
            idx = cmd.index(sync_module.HERMES)
            self.assertEqual(cmd[idx:], [
                sync_module.HERMES, "--yolo", "chat",
                "--provider", "zai-coding-plan", "-m", "glm-5.3", "--max-turns", "500",
                "-q", "resolve merge",
            ])

    def test_migration_integrity_ignores_historical_duplicates_and_catches_new_collisions(self):
        with tempfile.TemporaryDirectory() as td:
            mig = Path(td) / "migrations"
            mig.mkdir()
            for name in (
                "060_add_user_language.up.sql",
                "060_issue_origin_quick_create.up.sql",
                "480_clean_upstream.up.sql",
                "9029_private_runtime_peer_policy.up.sql",
            ):
                (mig / name).write_text("-- sql\n", encoding="utf-8")

            # Historical 060 duplicates do not block a clean new migration.
            clean_errors = sync_module.check_migration_files(
                mig,
                new_migrations=["server/migrations/480_clean_upstream.up.sql"],
                baseline_9xxx=["9029_private_runtime_peer_policy.up.sql"],
            )
            self.assertEqual(clean_errors, [])

            # A newly added migration colliding with an existing version fails, as does a deleted 9xxx.
            (mig / "480_collision.up.sql").write_text("-- sql\n", encoding="utf-8")
            errors = sync_module.check_migration_files(
                mig,
                new_migrations=["server/migrations/480_collision.up.sql"],
                baseline_9xxx=[
                    "9029_private_runtime_peer_policy.up.sql",
                    "9028_member_rescope_directive_idx.up.sql",
                ],
            )
            self.assertTrue(any("duplicate migration version 480" in e for e in errors))
            self.assertTrue(any("9028_member_rescope_directive_idx.up.sql" in e for e in errors))

    def test_missing_required_local_fork_test_fails_gate(self):
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)

            def handle(args, cwd):
                if args[:3] == ["git", "rev-parse", "--verify"]:
                    return sync_module.Result(1)
                if args[:3] == ["git", "merge-base", "--is-ancestor"]:
                    return sync_module.Result(0)
                return sync_module.Result(0)

            engine = make_sync(tmp, FakeRunner(handle), create_fork_tests=False)
            with self.assertRaisesRegex(sync_module.SyncError, "Required local fork test is missing"):
                engine.run_local_gates()

    def test_happy_path_opens_pr_waits_for_ci_and_never_pushes_or_merges_main(self):
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)

            def handle(args, cwd):
                if args[:3] == ["git", "rev-parse", "HEAD"]:
                    return sync_module.Result(0, CANDIDATE + "\n")
                if args[:3] == ["git", "status", "--porcelain"]:
                    return sync_module.Result(0)
                if args[:3] == ["git", "rev-parse", "--verify"]:
                    return sync_module.Result(1)
                if args[:3] == ["git", "merge-base", "--is-ancestor"]:
                    return sync_module.Result(0)
                if args[:3] == ["git", "diff", "--name-only"]:
                    return sync_module.Result(0, "server/migrations/480_upstream.up.sql\n")
                if args[:3] == ["gh", "pr", "list"]:
                    return sync_module.Result(0, "[]")
                if args[:3] == ["gh", "pr", "create"]:
                    return sync_module.Result(0, PR_URL + "\n")
                if args[:3] == ["gh", "run", "list"]:
                    return sync_module.Result(0, json.dumps([ci_run()]))
                return sync_module.Result(0)

            runner = FakeRunner(handle)
            engine = make_sync(tmp, runner)
            engine.publish_and_verify_pr()

            self.assertEqual(engine.receipt.pr_url, PR_URL)
            self.assertEqual(engine.receipt.candidate_sha, CANDIDATE)
            self.assertEqual(engine.receipt.new_migrations, ["server/migrations/480_upstream.up.sql"])
            self.assertFalse(any(call[:3] == ["gh", "pr", "merge"] for call in runner.calls))
            pushes = [call for call in runner.calls if call[:2] == ["git", "push"]]
            self.assertEqual(len(pushes), 1)
            self.assertIn("HEAD:refs/heads/sync/upstream-20261209-020000", pushes[0])
            self.assertFalse(any("refs/heads/main" in arg for arg in pushes[0]))
            self.assertFalse(any("force" in arg for arg in pushes[0]))

    def test_merge_retry_reapplies_aborted_merge_and_retries_timeout(self):
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            attempts = {"n": 0}
            upstream_merged = {"ok": False}

            def handle(args, cwd):
                if args[:2] == ["git", "merge"] and "--no-ff" in args:
                    return sync_module.Result(1, "", "CONFLICT")
                if args[:3] == ["git", "status", "--porcelain"]:
                    return sync_module.Result(0)
                if args[:3] == ["git", "rev-parse", "--verify"]:
                    return sync_module.Result(1)
                if args[:3] == ["git", "merge-base", "--is-ancestor"]:
                    if args[3] == UPSTREAM_SHA:
                        return sync_module.Result(0 if upstream_merged["ok"] else 1)
                    return sync_module.Result(0)
                if args[0] == "env":
                    attempts["n"] += 1
                    if attempts["n"] == 1:
                        raise subprocess.TimeoutExpired(args, 7200, output="partial", stderr="slow")
                    upstream_merged["ok"] = True
                    return sync_module.Result(0, "merged cleanly")
                return sync_module.Result(0)

            runner = FakeRunner(handle)
            engine = make_sync(tmp, runner, max_delegation_attempts=2)
            engine.merge_upstream()

            self.assertEqual(attempts["n"], 2)
            merge_calls = [c for c in runner.calls if c[:2] == ["git", "merge"] and "--no-ff" in c]
            self.assertEqual(len(merge_calls), 2)

    def test_ci_fix_refuses_protected_gate_modifications_with_no_renames(self):
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            current = {"sha": CANDIDATE}

            def handle(args, cwd):
                if args[:3] == ["git", "rev-parse", "HEAD"]:
                    return sync_module.Result(0, current["sha"] + "\n")
                if args[:3] == ["git", "status", "--porcelain"]:
                    return sync_module.Result(0)
                if args[:3] == ["git", "rev-parse", "--verify"]:
                    return sync_module.Result(1)
                if args[:3] == ["git", "merge-base", "--is-ancestor"]:
                    return sync_module.Result(0)
                if args[:4] == ["git", "diff", "--name-only", "--no-renames"]:
                    return sync_module.Result(0, ".github/workflows/ci.yml\n")
                if args[:3] == ["git", "diff", "--name-only"]:
                    return sync_module.Result(0, "")
                if args[:3] == ["gh", "pr", "list"]:
                    return sync_module.Result(0, json.dumps([{"url": PR_URL}]))
                if args[:3] == ["gh", "run", "list"]:
                    return sync_module.Result(0, json.dumps([ci_run(sha=CANDIDATE, conclusion="failure")]))
                if args[:3] == ["gh", "run", "view"]:
                    return sync_module.Result(0, "FAIL TestSomething")
                if args[0] == "env":
                    current["sha"] = FIXED_SHA
                    return sync_module.Result(0, "edited workflow")
                return sync_module.Result(0)

            runner = FakeRunner(handle)
            engine = make_sync(tmp, runner, max_ci_rounds=2)
            with self.assertRaisesRegex(sync_module.SyncError, "protected qualification gates"):
                engine.publish_and_verify_pr()
            self.assertTrue(any(c[:4] == ["git", "diff", "--name-only", "--no-renames"] for c in runner.calls))

    def test_check_install_verifies_notify_cmd_and_receipt(self):
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            notify = tmp / "notify"
            service = f"[Service]\nExecStart=/usr/bin/python3 /usr/local/lib/x.py run --notify-cmd {notify}\n"
            runner = FakeRunner(lambda args, cwd: sync_module.Result(
                0,
                "active\n" if args[1] == "is-active"
                else "enabled\n" if args[1] == "is-enabled"
                else service if args[2] == sync_module.SERVICE_NAME
                else "[Timer]\n",
            ))

            failures = sync_module.check_install(runner, state_root=tmp)
            self.assertTrue(any("not executable" in f for f in failures))

            notify.write_text("#!/bin/sh\nexit 0\n", encoding="utf-8")
            notify.chmod(0o755)
            self.assertEqual(sync_module.check_install(runner, state_root=tmp), [])

            report = tmp / "reports" / "latest.json"
            report.parent.mkdir(parents=True)
            report.write_text(json.dumps({"status": "pr_ready"}), encoding="utf-8")
            self.assertEqual(sync_module.check_install(runner, state_root=tmp), [])

    def test_send_notification_delivers_on_pr_ready_and_failed_only(self):
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            sent: list[str] = []

            def fake_run(argv, **kwargs):
                sent.append(kwargs["input"])
                return subprocess.CompletedProcess(argv, 0, "", "")

            with mock.patch.object(sync_module.subprocess, "run", side_effect=fake_run):
                notify = tmp / "notify"
                unchanged = sync_module.Receipt("20261209-020000", "sync/upstream-20261209-020000", status="unchanged")
                self.assertFalse(sync_module.send_notification(notify, tmp, unchanged))
                self.assertEqual(sent, [])

                ready = sync_module.Receipt(
                    "20261209-020000", "sync/upstream-20261209-020000", status="pr_ready",
                    upstream_sha=UPSTREAM_SHA, behind_count=200, pr_url=PR_URL,
                    new_migrations=["server/migrations/480_foo.up.sql"],
                )
                self.assertTrue(sync_module.send_notification(notify, tmp, ready))
                self.assertIn("PR READY", sent[-1])
                self.assertIn("480_foo.up.sql", sent[-1])
                self.assertIn("do NOT squash", sent[-1])

    def test_delegation_waits_out_gateway_draining_without_burning_attempts(self):
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            calls = {"n": 0}
            sleeps: list[float] = []
            merged = {"ok": False}

            def handle(args, cwd):
                if args[:2] == ["git", "merge"] and "--no-ff" in args:
                    return sync_module.Result(1, "", "CONFLICT")
                if args[:3] == ["git", "status", "--porcelain"]:
                    return sync_module.Result(0)
                if args[:3] == ["git", "rev-parse", "--verify"]:
                    return sync_module.Result(1)
                if args[:3] == ["git", "merge-base", "--is-ancestor"]:
                    if args[3] == UPSTREAM_SHA:
                        return sync_module.Result(0 if merged["ok"] else 1)
                    return sync_module.Result(0)
                if args[0] == "env":
                    calls["n"] += 1
                    if calls["n"] < 3:
                        return sync_module.Result(1, "Gateway draining: service_draining", "")
                    merged["ok"] = True
                    return sync_module.Result(0, "merged cleanly")
                return sync_module.Result(0)

            engine = make_sync(tmp, FakeRunner(handle), max_delegation_attempts=1)
            engine.sleeper = lambda sec: sleeps.append(sec)
            engine.merge_upstream()
            self.assertEqual(calls["n"], 3)
            self.assertEqual(sleeps, [20, 20])

    def test_collect_failed_ci_excerpt_uses_leaf_job_errors(self):
        with tempfile.TemporaryDirectory() as td:
            def handle(args, cwd):
                if args[:4] == ["gh", "run", "view", "500"] and "--json" in args:
                    return sync_module.Result(0, json.dumps({
                        "jobs": [
                            {"databaseId": 1, "name": "backend", "conclusion": "failure"},
                            {"databaseId": 2, "name": "backend-tests", "conclusion": "failure"},
                        ]
                    }))
                if args[:2] == ["gh", "api"] and "jobs/2/logs" in args[2]:
                    return sync_module.Result(0, "ok pkg/a\n--- FAIL: TestFoo (0.01s)\n    foo_test.go:12: boom\n")
                return sync_module.Result(0)

            engine = make_sync(Path(td), FakeRunner(handle))
            excerpt = engine._collect_failed_ci_excerpt(500)
            self.assertIn("=== backend-tests ===", excerpt)
            self.assertIn("--- FAIL: TestFoo", excerpt)
            self.assertNotIn("=== backend ===", excerpt)

    def test_auto_merge_merges_clean_pr_and_blocks_destructive_or_codex_findings(self):
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            mig = tmp / "state" / "worktrees" / "20261209-020000" / "server" / "migrations"
            mig.mkdir(parents=True)
            (mig / "480_safe.up.sql").write_text("CREATE INDEX CONCURRENTLY idx_x ON t(a);\n", encoding="utf-8")
            (mig / "481_drop.up.sql").write_text("ALTER TABLE foo DROP COLUMN bar;\n", encoding="utf-8")

            codex_bot = {"login": "chatgpt-codex-connector[bot]", "type": "Bot"}
            codex_clean = json.dumps([{
                "user": codex_bot,
                "body": f'<!-- codex-review-state:v1 {{"code_review":{{"commit_sha":"{CANDIDATE}","has_unresolved_findings":false,"status":"completed"}}}} -->'
            }])
            codex_spoofed = json.dumps([{
                "user": {"login": "random-user", "type": "User"},
                "body": f'<!-- codex-review-state:v1 {{"code_review":{{"commit_sha":"{CANDIDATE}","has_unresolved_findings":false,"status":"completed"}}}} -->'
            }])
            codex_dirty = json.dumps([{
                "user": codex_bot,
                "body": f'<!-- codex-review-state:v1 {{"code_review":{{"commit_sha":"{CANDIDATE}","has_unresolved_findings":true,"status":"completed"}}}} -->'
            }])

            # 1. Clean safe migration + trusted Codex bot -> merges pinned to exact SHA
            runner = FakeRunner(lambda args, cwd: sync_module.Result(0, codex_clean if args[:2] == ["gh", "api"] else ""))
            engine = make_sync(tmp, runner, auto_merge=True, codex_review_timeout_seconds=0)
            engine.receipt.pr_url = PR_URL
            engine.receipt.candidate_sha = CANDIDATE
            engine.receipt.new_migrations = ["server/migrations/480_safe.up.sql"]
            self.assertTrue(engine._maybe_auto_merge())
            merge_calls = [c for c in runner.calls if c[:3] == ["gh", "pr", "merge"]]
            self.assertEqual(len(merge_calls), 1)
            self.assertIn("--merge", merge_calls[0])
            self.assertIn("--match-head-commit", merge_calls[0])
            self.assertIn(CANDIDATE, merge_calls[0])

            # 2. Spoofed Codex marker from non-bot user -> ignored and skips merge
            runner_spoof = FakeRunner(lambda args, cwd: sync_module.Result(0, codex_spoofed if args[:2] == ["gh", "api"] else ""))
            engine_spoof = make_sync(tmp, runner_spoof, auto_merge=True, codex_review_timeout_seconds=0)
            engine_spoof.receipt.pr_url = PR_URL
            engine_spoof.receipt.candidate_sha = CANDIDATE
            engine_spoof.receipt.new_migrations = ["server/migrations/480_safe.up.sql"]
            self.assertFalse(engine_spoof._maybe_auto_merge())
            self.assertFalse(any(c[:3] == ["gh", "pr", "merge"] for c in runner_spoof.calls))

            # 2. Destructive migration -> skips merge
            runner2 = FakeRunner(lambda args, cwd: sync_module.Result(0, codex_clean if args[:2] == ["gh", "api"] else ""))
            engine2 = make_sync(tmp, runner2, auto_merge=True, codex_review_timeout_seconds=0)
            engine2.receipt.pr_url = PR_URL
            engine2.receipt.candidate_sha = CANDIDATE
            engine2.receipt.new_migrations = ["server/migrations/481_drop.up.sql"]
            self.assertFalse(engine2._maybe_auto_merge())
            self.assertIn("481_drop.up.sql", engine2.receipt.auto_merge_skipped_reason or "")
            self.assertFalse(any(c[:3] == ["gh", "pr", "merge"] for c in runner2.calls))

            # 3. Unresolved Codex findings -> skips merge
            runner3 = FakeRunner(lambda args, cwd: sync_module.Result(0, codex_dirty if args[:2] == ["gh", "api"] else ""))
            engine3 = make_sync(tmp, runner3, auto_merge=True, codex_review_timeout_seconds=0)
            engine3.receipt.pr_url = PR_URL
            engine3.receipt.candidate_sha = CANDIDATE
            engine3.receipt.new_migrations = ["server/migrations/480_safe.up.sql"]
            self.assertFalse(engine3._maybe_auto_merge())
            self.assertIn("unresolved findings", engine3.receipt.auto_merge_skipped_reason or "")
            self.assertFalse(any(c[:3] == ["gh", "pr", "merge"] for c in runner3.calls))


if __name__ == "__main__":
    unittest.main()
