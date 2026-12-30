#!/usr/bin/env python3
"""Install or run the weekly, PR-gated multica-ai/multica upstream sync."""

from __future__ import annotations

import argparse
from dataclasses import asdict, dataclass, field
from datetime import UTC, datetime
import json
import os
from pathlib import Path
import re
import shlex
import shutil
import subprocess
import sys
import time
from typing import Any, Callable, Iterable, Sequence

UNIT_NAME = "oss-multica-upstream-sync.timer"
SERVICE_NAME = "oss-multica-upstream-sync.service"
SCRIPT_NAME = "oss_multica_upstream_sync.py"
DEFAULT_STATE_ROOT = Path("/var/lib/oss-multica-upstream-sync")
DEFAULT_UNIT_DIR = Path("/etc/systemd/system")
DEFAULT_LIB_DIR = Path("/usr/local/lib/oss-multica-upstream-sync")
UPSTREAM_URL = "https://github.com/multica-ai/multica.git"
FORK_URL = "https://github.com/Git-on-my-level/multica.git"
FORK_REPO = "Git-on-my-level/multica"
HERMES = "/home/ubuntu/.local/bin/hermes"
LOCAL_FORK_TESTS = (
    "scripts/install-fork.test.sh",
    "scripts/selfhost-fork-env.test.sh",
)
PROTECTED_GATE_FILES = frozenset((
    ".github/ci-paths.json",
    "scripts/ci-scope.mjs",
    *LOCAL_FORK_TESTS,
))
PROTECTED_GATE_PREFIXES = (".github/workflows/",)
MIGRATION_RE = re.compile(r"^(\d+)_.*\.(up|down)\.sql$")
DESTRUCTIVE_SQL_RE = re.compile(r"\bDROP\s+(?:TABLE|COLUMN)\b", re.IGNORECASE)
AGGREGATOR_CI_JOBS = frozenset(("backend", "frontend"))
CODEX_STATE_RE = re.compile(r"<!--\s*codex-review-state:v1\s*(\{.*?\})\s*-->", re.DOTALL)
CODEX_REVIEW_BOT_LOGINS = frozenset(("chatgpt-codex-connector[bot]",))
CI_ERROR_LINE_RE = re.compile(
    r"(--- FAIL:|FAIL\s+github\.com/|error TS\d+|Error:|panic:|undefined:|_test\.go:\d+:|##\[error\])"
)


class SyncError(RuntimeError):
    """A gate failed; the run must not claim a ready sync PR."""


class CIFailedError(SyncError):
    """CI completed without success for an exact candidate SHA."""

    def __init__(self, message: str, run: dict[str, Any]) -> None:
        super().__init__(message)
        self.run = run


@dataclass
class Result:
    returncode: int
    stdout: str = ""
    stderr: str = ""


class CommandRunner:
    """Captured subprocess execution without invoking a shell."""

    def __init__(self) -> None:
        self.deadline: float | None = None
        self.monotonic: Callable[[], float] = time.monotonic

    def __call__(self, args: Sequence[str], cwd: Path | None = None, check: bool = True) -> Result:
        long_operation = HERMES in args or (len(args) >= 2 and args[0] == "make")
        cap = (2 if long_operation else 0.5) * 60 * 60
        timeout, budget_bound = self._timeout(cap)
        try:
            completed = subprocess.run(
                list(args), cwd=cwd, check=False, capture_output=True,
                timeout=timeout, text=True, encoding="utf-8", errors="replace",
            )
        except subprocess.TimeoutExpired as exc:
            if budget_bound:
                raise SyncError("Multica upstream sync exceeded its overall run budget") from exc
            raise
        result = Result(completed.returncode, completed.stdout, completed.stderr)
        if check and result.returncode:
            raise SyncError(f"{args[0]} command exited {result.returncode}")
        return result

    def _timeout(self, cap: float) -> tuple[float, bool]:
        if self.deadline is None:
            return cap, False
        remaining = self.deadline - self.monotonic()
        if remaining <= 0:
            raise SyncError("Multica upstream sync exceeded its overall run budget")
        if remaining < cap:
            return remaining, True
        return cap, False


Runner = Callable[[Sequence[str], Path | None, bool], Result]


@dataclass(frozen=True)
class Config:
    state_root: Path = DEFAULT_STATE_ROOT
    upstream_url: str = UPSTREAM_URL
    fork_url: str = FORK_URL
    fork_repo: str = FORK_REPO
    ci_timeout_seconds: int = 60 * 60
    ci_poll_seconds: int = 30
    max_ci_rounds: int = 2
    max_run_seconds: int = 6 * 60 * 60
    model: str | None = None
    provider: str | None = None
    max_turns: int | None = None
    max_delegation_attempts: int = 3
    delegation_backoff_seconds: int = 30
    notify_cmd: Path | None = None
    keep_worktrees: int = 2
    local_fork_tests: tuple[str, ...] = LOCAL_FORK_TESTS
    auto_merge: bool = False
    codex_review_timeout_seconds: int = 5 * 60


@dataclass
class Receipt:
    run_id: str
    candidate_branch: str
    status: str = "running"
    upstream_sha: str | None = None
    fork_main_sha: str | None = None
    candidate_sha: str | None = None
    behind_count: int = 0
    ahead_count: int = 0
    new_migrations: list[str] = field(default_factory=list)
    pr_url: str | None = None
    ci_run_url: str | None = None
    error: str | None = None
    auto_merge_skipped_reason: str | None = None


def write_report(state_root: Path, receipt: Receipt) -> None:
    """Write the sanitized receipt as JSON and Markdown."""
    reports = state_root / "reports"
    reports.mkdir(parents=True, exist_ok=True)
    for name, content in (
        (f"{receipt.run_id}.json", _json_report(receipt)),
        (f"{receipt.run_id}.md", _markdown_report(receipt)),
        ("latest.json", _json_report(receipt)),
        ("latest.md", _markdown_report(receipt)),
    ):
        destination = reports / name
        staging = reports / f".{name}.new"
        staging.write_text(content, encoding="utf-8")
        os.replace(staging, destination)


def _json_report(receipt: Receipt) -> str:
    return json.dumps(asdict(receipt), indent=2, sort_keys=True) + "\n"


def _markdown_report(receipt: Receipt) -> str:
    lines = [f"# Multica upstream sync {receipt.run_id}", "", f"**Status: {receipt.status}**", ""]
    if receipt.status == "unchanged":
        lines.extend(["Fork main already contains upstream/main; no PR opened.", ""])
    if receipt.error:
        lines.extend([f"Failure: {receipt.error}", ""])
    lines.extend([
        f"- Upstream main: `{receipt.upstream_sha or 'unresolved'}`",
        f"- Fork main baseline: `{receipt.fork_main_sha or 'unresolved'}`",
        f"- Candidate: `{receipt.candidate_sha or 'unresolved'}`",
        f"- Candidate branch: `{receipt.candidate_branch}`",
        f"- Divergence at start: `{receipt.behind_count}` behind, `{receipt.ahead_count}` ahead",
        f"- PR: {receipt.pr_url or 'not opened'}",
        f"- CI: {receipt.ci_run_url or 'not verified'}",
    ])
    if receipt.new_migrations:
        lines.append("- New SQL migrations:")
        lines.extend(f"  - `{path}`" for path in receipt.new_migrations)
    return "\n".join(lines) + "\n"


def append_run_log(
        state_root: Path, run_id: str, heading: str, result: Result,
        *, tail_chars: int = 8192) -> None:
    """Persist bounded command output under reports/<run_id>.log."""
    reports = state_root / "reports"
    reports.mkdir(parents=True, exist_ok=True)
    log_path = reports / f"{run_id}.log"
    timestamp = datetime.now(UTC).strftime("%Y-%m-%dT%H:%M:%SZ")
    chunks = [f"=== {timestamp} {heading} (rc={result.returncode}) ===\n"]
    if result.stdout:
        chunks.append("--- stdout (tail) ---\n" + result.stdout[-tail_chars:].rstrip() + "\n")
    if result.stderr:
        chunks.append("--- stderr (tail) ---\n" + result.stderr[-tail_chars:].rstrip() + "\n")
    chunks.append("\n")
    with log_path.open("a", encoding="utf-8") as handle:
        handle.write("".join(chunks))
    try:
        log_path.chmod(0o600)
    except OSError:
        pass


def format_notification(state_root: Path, receipt: Receipt) -> str | None:
    """Return a concise Telegram alert for pr_ready or failed runs; skip unchanged."""
    if receipt.status == "failed":
        lines = [
            f"Multica upstream sync FAILED ({receipt.run_id})",
            f"Error: {receipt.error or 'unknown error'}",
            f"Upstream main: {(receipt.upstream_sha or 'unresolved')[:10]} ({receipt.behind_count} behind)",
        ]
        if receipt.pr_url:
            lines.append(f"PR: {receipt.pr_url}")
        if receipt.ci_run_url:
            lines.append(f"CI: {receipt.ci_run_url}")
        lines.append(f"Report: {state_root / 'reports' / f'{receipt.run_id}.md'}")
        return "\n".join(lines)
    if receipt.status == "merged":
        lines = [
            f"Multica upstream sync MERGED ({receipt.run_id})",
            f"PR: {receipt.pr_url or 'unknown'}",
            f"Upstream main: {(receipt.upstream_sha or 'unresolved')[:10]} ({receipt.behind_count} commits merged)",
            "Merged with a merge commit; multica-01 auto-deploys main within 1h.",
        ]
        if receipt.new_migrations:
            preview = ", ".join(Path(p).name for p in receipt.new_migrations[:6])
            extra = f" (+{len(receipt.new_migrations) - 6} more)" if len(receipt.new_migrations) > 6 else ""
            lines.append(f"New SQL migrations ({len(receipt.new_migrations)}): {preview}{extra}")
        if receipt.ci_run_url:
            lines.append(f"CI (green): {receipt.ci_run_url}")
        return "\n".join(lines)
    if receipt.status == "pr_ready":
        lines = [
            f"Multica upstream sync PR READY ({receipt.run_id})",
            f"PR: {receipt.pr_url or 'unknown'}",
            f"Upstream main: {(receipt.upstream_sha or 'unresolved')[:10]} ({receipt.behind_count} commits merged)",
            "Merge with a merge commit (do NOT squash); multica-01 auto-deploys main within 1h.",
        ]
        if receipt.auto_merge_skipped_reason:
            lines.append(f"Auto-merge skipped: {receipt.auto_merge_skipped_reason}")
        if receipt.new_migrations:
            preview = ", ".join(Path(p).name for p in receipt.new_migrations[:6])
            extra = f" (+{len(receipt.new_migrations) - 6} more)" if len(receipt.new_migrations) > 6 else ""
            lines.append(f"New SQL migrations ({len(receipt.new_migrations)}): {preview}{extra}")
        else:
            lines.append("New SQL migrations: none")
        if receipt.ci_run_url:
            lines.append(f"CI (green): {receipt.ci_run_url}")
        return "\n".join(lines)
    return None


def send_notification(notify_cmd: Path | None, state_root: Path, receipt: Receipt) -> bool:
    """Deliver a concise summary via notify_cmd; never masks a completed run."""
    if not notify_cmd:
        return False
    body = format_notification(state_root, receipt)
    if not body:
        return False
    try:
        completed = subprocess.run(
            [str(notify_cmd)], input=body, text=True, capture_output=True,
            timeout=60, check=False,
        )
    except (OSError, subprocess.SubprocessError) as exc:
        print(f"Notification delivery failed: {exc}", file=sys.stderr)
        return False
    if completed.returncode != 0:
        detail = (completed.stderr or completed.stdout).strip()
        print(
            f"Notification command exited {completed.returncode}" + (f": {detail}" if detail else ""),
            file=sys.stderr,
        )
        return False
    return True


def install_files(unit_dir: Path = DEFAULT_UNIT_DIR, lib_dir: Path = DEFAULT_LIB_DIR) -> None:
    """Install immutable units and script without enabling or starting anything."""
    source_dir = Path(__file__).resolve().parent
    unit_dir.mkdir(parents=True, exist_ok=True)
    lib_dir.mkdir(parents=True, exist_ok=True)
    _copy_if_changed(source_dir / UNIT_NAME, unit_dir / UNIT_NAME, 0o644)
    _copy_if_changed(source_dir / SERVICE_NAME, unit_dir / SERVICE_NAME, 0o644)
    _copy_if_changed(source_dir / SCRIPT_NAME, lib_dir / SCRIPT_NAME, 0o755)
    print("Installed units and orchestrator; the timer remains disabled and inactive.")
    print("To enable it: sudo systemctl daemon-reload && "
          f"sudo systemctl enable --now {UNIT_NAME}")


def _copy_if_changed(source: Path, destination: Path, mode: int) -> None:
    if destination.exists() and destination.read_bytes() == source.read_bytes():
        destination.chmod(mode)
        return
    staging = destination.with_name(f".{destination.name}.new")
    shutil.copyfile(source, staging)
    staging.chmod(mode)
    os.replace(staging, destination)


def _extract_service_notify_cmd(service_text: str) -> Path | None:
    for line in service_text.splitlines():
        stripped = line.strip()
        if not stripped.startswith("ExecStart="):
            continue
        try:
            tokens = shlex.split(stripped.partition("=")[2])
        except ValueError:
            return None
        for idx, token in enumerate(tokens):
            if token == "--notify-cmd" and idx + 1 < len(tokens):
                return Path(tokens[idx + 1])
            if token.startswith("--notify-cmd="):
                return Path(token.partition("=")[2])
    return None


def check_install(
        runner: Runner, state_root: Path = DEFAULT_STATE_ROOT,
        now: float | None = None) -> list[str]:
    """Require durable timer presence, executable notifier, and a healthy latest receipt."""
    failures: list[str] = []
    service_text = ""
    for unit in (SERVICE_NAME, UNIT_NAME):
        result = runner(["systemctl", "cat", unit], None, False)
        if result.returncode or not result.stdout.strip():
            failures.append(f"{unit} is missing")
        elif unit == SERVICE_NAME:
            service_text = result.stdout
    notify_path = _extract_service_notify_cmd(service_text)
    if notify_path and not (notify_path.is_file() and os.access(notify_path, os.X_OK)):
        failures.append(f"configured notify command is not executable: {notify_path}")
    enabled = runner(["systemctl", "is-enabled", UNIT_NAME], None, False)
    if enabled.returncode or enabled.stdout.strip() != "enabled":
        failures.append(f"{UNIT_NAME} is not enabled")
    active = runner(["systemctl", "is-active", UNIT_NAME], None, False)
    if active.returncode or active.stdout.strip() != "active":
        failures.append(f"{UNIT_NAME} is not active")
    latest = state_root / "reports" / "latest.json"
    if latest.is_file():
        try:
            receipt = json.loads(latest.read_text(encoding="utf-8-sig"))
            status = receipt.get("status")
            if status == "failed":
                failures.append("last sync failed; see the latest report")
            elif status == "running" and (time.time() if now is None else now) - latest.stat().st_mtime > 8 * 60 * 60:
                failures.append("last sync receipt is stale")
            elif status not in {"pr_ready", "merged", "running", "unchanged"}:
                failures.append("last sync receipt has an invalid status")
        except (OSError, ValueError, TypeError):
            failures.append("last sync receipt is unreadable")
    return failures


def _touches_protected_gates(paths: Iterable[str]) -> list[str]:
    return sorted({
        path for path in paths
        if path in PROTECTED_GATE_FILES
        or any(path.startswith(prefix) for prefix in PROTECTED_GATE_PREFIXES)
    })


def check_migration_files(
        migrations_dir: Path, *,
        new_migrations: Iterable[str] = (),
        baseline_9xxx: Iterable[str] = ()) -> list[str]:
    """Validate no new migration version collisions and no deleted 9xxx fork overlays.

    Pre-existing historical duplicates in fork/main (e.g. 060_*) are ignored unless
    a newly added migration collides with them or with another new migration.
    """
    errors: list[str] = []
    if not migrations_dir.is_dir():
        return [f"missing migrations directory: {migrations_dir}"]
    added_names = {Path(p).name for p in new_migrations}
    seen: dict[tuple[str, str], list[str]] = {}
    present: set[str] = set()
    for entry in sorted(migrations_dir.iterdir()):
        if not entry.is_file():
            continue
        present.add(entry.name)
        match = MIGRATION_RE.match(entry.name)
        if not match:
            continue
        key = (match.group(1), match.group(2))
        seen.setdefault(key, []).append(entry.name)
    for (version, direction), names in sorted(seen.items()):
        if len(names) > 1 and any(name in added_names for name in names):
            errors.append(
                f"duplicate migration version {version} ({direction}): {', '.join(names)}"
            )
    for name in sorted(set(baseline_9xxx)):
        if name not in present:
            errors.append(f"fork 9xxx migration was deleted: {name}")
    return errors


def wait_for_ci(
        runner: Runner, repository: str, branch: str, candidate_sha: str,
        timeout_seconds: int, poll_seconds: int,
        sleeper: Callable[[float], None] = time.sleep,
        monotonic: Callable[[], float] = time.monotonic) -> dict[str, Any]:
    """Wait for the newest Multica CI workflow run matching branch and exact head SHA."""
    deadline = monotonic() + timeout_seconds
    while True:
        result = runner([
            "gh", "run", "list", "--repo", repository, "--workflow", "ci.yml",
            "--branch", branch, "--limit", "50", "--json",
            "databaseId,url,headBranch,headSha,status,conclusion,event",
        ], None, True)
        try:
            rows = json.loads(result.stdout or "[]")
        except json.JSONDecodeError as exc:
            raise SyncError("CI returned an unreadable run list") from exc
        matching = [
            row for row in rows
            if row.get("headBranch") == branch and row.get("headSha") == candidate_sha
        ]
        matching.sort(key=lambda row: int(row.get("databaseId", 0)), reverse=True)
        if matching:
            newest = matching[0]
            if newest.get("status") == "completed":
                if newest.get("conclusion") == "success":
                    return newest
                raise CIFailedError(f"CI failed for exact candidate {candidate_sha}", newest)
        if monotonic() >= deadline:
            raise SyncError(f"No successful CI run matched {branch} at {candidate_sha}")
        sleeper(min(poll_seconds, max(0, deadline - monotonic())))


class MulticaUpstreamSync:
    def __init__(
            self, config: Config, receipt: Receipt, runner: Runner | None = None,
            sleeper: Callable[[float], None] = time.sleep,
            monotonic: Callable[[], float] = time.monotonic):
        self.config = config
        self.receipt = receipt
        self.runner = runner or CommandRunner()
        self.sleeper = sleeper
        self.monotonic = monotonic
        self.control = config.state_root / "control"
        self.candidate = config.state_root / "worktrees" / receipt.run_id
        self.deadline = monotonic() + config.max_run_seconds
        self._baseline_9xxx: list[str] = []
        if isinstance(self.runner, CommandRunner):
            self.runner.deadline = self.deadline
            self.runner.monotonic = monotonic

    def git(self, *args: str, cwd: Path | None = None, check: bool = True) -> Result:
        return self.runner(["git", *args], cwd=cwd or self.control, check=check)

    def git_text(self, *args: str, cwd: Path | None = None) -> str:
        return self.git(*args, cwd=cwd).stdout.strip()

    def remaining_seconds(self) -> int:
        remaining = self.deadline - self.monotonic()
        if remaining <= 0:
            raise SyncError("Multica upstream sync exceeded its overall run budget")
        return int(remaining)

    def run(self) -> None:
        self.prepare()
        if self._already_contains_upstream():
            self.receipt.status = "unchanged"
            return
        self.merge_upstream()
        self.publish_and_verify_pr()
        if self.receipt.status == "running":
            if self.config.auto_merge and self._maybe_auto_merge():
                self.receipt.status = "merged"
            else:
                self.receipt.status = "pr_ready"

    def prepare(self) -> None:
        self.config.state_root.mkdir(parents=True, exist_ok=True)
        self.control.mkdir(parents=True, exist_ok=True)
        if not (self.control / ".git").exists():
            self.git("init", "--quiet", ".")
        self._configure_remotes()
        self.git("config", "user.name", "OSS Multica Upstream Sync")
        self.git("config", "user.email", "oss-multica-upstream-sync@localhost")
        # Branch heads only (--no-tags): fork and upstream share semver tag names.
        self.git("fetch", "--no-tags", "upstream", "+refs/heads/main:refs/remotes/upstream/main")
        self.git("fetch", "--no-tags", "fork", "+refs/heads/main:refs/remotes/fork/main")
        self.receipt.upstream_sha = self.git_text("rev-parse", "refs/remotes/upstream/main")
        self.receipt.fork_main_sha = self.git_text("rev-parse", "refs/remotes/fork/main")
        counts = self.git_text(
            "rev-list", "--left-right", "--count",
            f"{self.receipt.fork_main_sha}...{self.receipt.upstream_sha}",
        ).split()
        if len(counts) == 2 and counts[0].isdigit() and counts[1].isdigit():
            self.receipt.ahead_count = int(counts[0])
            self.receipt.behind_count = int(counts[1])
        self.candidate.parent.mkdir(parents=True, exist_ok=True)
        self._prune_old_worktrees()
        self.git("worktree", "add", "--detach", str(self.candidate), "refs/remotes/fork/main")
        self.assert_clean_candidate()
        self._baseline_9xxx = self._list_baseline_9xxx_migrations()

    def _configure_remotes(self) -> None:
        existing = set(self.git_text("remote").splitlines())
        for name, url in (("upstream", self.config.upstream_url), ("fork", self.config.fork_url)):
            if name in existing:
                self.git("remote", "set-url", name, url)
            else:
                self.git("remote", "add", name, url)

    def _prune_old_worktrees(self) -> None:
        root = self.candidate.parent
        if not root.is_dir():
            return
        prior = sorted(
            (entry for entry in root.iterdir() if entry.is_dir() and entry.name != self.candidate.name),
            key=lambda entry: entry.name,
            reverse=True,
        )
        stale = prior[max(0, self.config.keep_worktrees):]
        if not stale:
            return
        for entry in stale:
            self.git("worktree", "remove", "--force", str(entry), check=False)
            if entry.exists():
                shutil.rmtree(entry, ignore_errors=True)
        self.git("worktree", "prune", check=False)

    def _already_contains_upstream(self) -> bool:
        assert self.receipt.upstream_sha and self.receipt.fork_main_sha
        contained = self.git(
            "merge-base", "--is-ancestor", self.receipt.upstream_sha, self.receipt.fork_main_sha,
            check=False,
        )
        return contained.returncode == 0

    def _list_baseline_9xxx_migrations(self) -> list[str]:
        assert self.receipt.fork_main_sha
        listing = self.git(
            "ls-tree", "--name-only", self.receipt.fork_main_sha, "server/migrations/",
            cwd=self.candidate, check=False,
        )
        if listing.returncode:
            return []
        names = []
        for raw in listing.stdout.splitlines():
            name = Path(raw).name
            if name.startswith("9") and MIGRATION_RE.match(name):
                names.append(name)
        return sorted(names)

    def merge_upstream(self) -> None:
        assert self.receipt.upstream_sha and self.receipt.fork_main_sha
        self.remaining_seconds()
        merged = self.git(
            "merge", "--no-ff", "--no-edit", "refs/remotes/upstream/main",
            "-m", f"merge: sync upstream main ({self.receipt.upstream_sha[:10]}) into fork",
            cwd=self.candidate, check=False,
        )
        if merged.returncode:
            self._delegate_merge_resolution()
        self.assert_merged_candidate()

    def _delegate_merge_resolution(self) -> None:
        assert self.receipt.upstream_sha and self.receipt.fork_main_sha
        prompt = f"""Resolve the in-progress upstream merge in this Multica fork worktree.
Work only in: {self.candidate}. Do not modify any other checkout or worktree.
Do not push to any remote, do not open/merge PRs, and do not run deployment or service lifecycle commands.
Upstream commit being merged: {self.receipt.upstream_sha}. Fork baseline: {self.receipt.fork_main_sha}.

Follow FORK.md strictly:
- Retain upstream behavior AND all fork overlays (*_fork.go, account pools, OMP/Devin/ZCode runtimes, host-scoped profiles, fork install/selfhost/desktop feed defaults, manual PR handoff).
- Preserve all existing 9xxx SQL migrations in server/migrations/; never delete them or introduce duplicate migration numbers.
- Never re-enable 9012/415 workspace_event capture triggers.
- Delete superseded fork files/tests only when upstream fully replaced them and tests prove fork behavior remains.
- If SQL queries or migrations changed and `go` is installed, run `make sqlc` and include generated updates; never hand-edit generated models.go.
- Run `bash scripts/install-fork.test.sh && bash scripts/selfhost-fork-env.test.sh` and focused `go build` / single-package checks only. Do NOT run the full `go test ./...` or `pnpm typecheck` suite locally on this 7 GB VM (it can OOM-kill the gateway); let GitHub Actions CI run the full suite.
- Complete the merge as a real merge commit (do NOT abort or squash) so both {self.receipt.fork_main_sha[:10]} and {self.receipt.upstream_sha[:10]} are ancestors of HEAD, leaving a clean working tree."""
        self._delegate_with_retries(
            base_prompt=prompt,
            heading=f"merge {self.receipt.upstream_sha[:10]}",
            failure_message=f"Hermes delegation failed while merging upstream {self.receipt.upstream_sha}",
        )

    def _delegate_with_retries(
            self, *, base_prompt: str, heading: str, failure_message: str) -> None:
        attempts = max(1, self.config.max_delegation_attempts)
        for attempt in range(1, attempts + 1):
            self.remaining_seconds()
            if attempt > 1:
                self._restore_aborted_merge()
            prompt = base_prompt
            if attempt > 1:
                prompt = (
                    f"Continuation attempt {attempt}/{attempts} after an interrupted or incomplete prior pass. "
                    f"Inspect `git status` and any active merge in {self.candidate} first; preserve valid "
                    "resolutions already in the worktree, finish remaining conflicts/checks, and leave a clean "
                    f"committed merge.\n\n{base_prompt}"
                )
            started = self.monotonic()
            result = self._run_hermes_with_drain_wait(prompt, f"{heading} attempt {attempt}/{attempts}")
            error = self._verify_delegation_result(result)
            if error is None:
                return
            if attempt == attempts:
                if result.returncode != 0:
                    raise SyncError(failure_message)
                raise SyncError(error)
            elapsed = self.monotonic() - started
            if elapsed < 60 and self.config.delegation_backoff_seconds > 0:
                delay = min(self.config.delegation_backoff_seconds * attempt, self.remaining_seconds())
                if delay > 0:
                    self.sleeper(delay)

    def _restore_aborted_merge(self) -> None:
        assert self.receipt.upstream_sha
        merged = self.git(
            "merge-base", "--is-ancestor", self.receipt.upstream_sha, "HEAD",
            cwd=self.candidate, check=False,
        )
        if merged.returncode == 0:
            return
        try:
            self.assert_clean_candidate()
        except SyncError:
            return
        self.git(
            "merge", "--no-ff", "--no-edit", "refs/remotes/upstream/main",
            "-m", f"merge: sync upstream main ({self.receipt.upstream_sha[:10]}) into fork",
            cwd=self.candidate, check=False,
        )

    def _verify_delegation_result(self, result: Result) -> str | None:
        if result.returncode != 0:
            return f"Hermes exited {result.returncode}"
        try:
            self.assert_merged_candidate()
        except SyncError as exc:
            return str(exc)
        return None

    def _run_hermes_with_drain_wait(self, prompt: str, heading: str) -> Result:
        """Wait out transient hermes-gateway draining without burning retry attempts."""
        max_waits = 18  # 18 * 20s = 6 min (> hermes-gateway TimeoutStopSec=240s)
        for wait_idx in range(max_waits + 1):
            result = self._run_hermes_once(prompt, heading)
            if not _is_gateway_draining(result) or wait_idx == max_waits:
                return result
            delay = min(20, self.remaining_seconds())
            if delay <= 0:
                return result
            self.sleeper(delay)
        return result  # pragma: no cover

    def _run_hermes_once(self, prompt: str, heading: str) -> Result:
        isolated = self.delegation_command(prompt, yolo=True)
        result = self._invoke_hermes(isolated)
        if result.returncode and _unsupported_yolo(result):
            self.remaining_seconds()
            isolated = self.delegation_command(prompt, yolo=False)
            result = self._invoke_hermes(isolated)
        append_run_log(self.config.state_root, self.receipt.run_id, heading, result)
        return result

    def _invoke_hermes(self, argv: Sequence[str]) -> Result:
        try:
            return self.runner(argv, self.candidate, False)
        except subprocess.TimeoutExpired as exc:
            self.remaining_seconds()
            stdout = exc.stdout.decode("utf-8", errors="replace") if isinstance(exc.stdout, bytes) else (exc.stdout or "")
            stderr = exc.stderr.decode("utf-8", errors="replace") if isinstance(exc.stderr, bytes) else (exc.stderr or "")
            return Result(124, stdout, f"{stderr}\nHermes delegation timed out".strip())

    def delegation_command(self, prompt: str, *, yolo: bool) -> list[str]:
        """Strip git/gh env and config paths to prevent accidental remote writes."""
        agent_state = self.config.state_root / "agent-state"
        agent_state.mkdir(parents=True, exist_ok=True)
        gitconfig = agent_state / "gitconfig"
        gitconfig.touch(exist_ok=True)
        gh_config = agent_state / "gh"
        gh_config.mkdir(exist_ok=True)
        argv = [HERMES]
        if yolo:
            argv.append("--yolo")
        argv.append("chat")
        if self.config.provider:
            argv.extend(["--provider", self.config.provider])
        if self.config.model:
            argv.extend(["-m", self.config.model])
        if self.config.max_turns is not None:
            argv.extend(["--max-turns", str(self.config.max_turns)])
        argv.extend(["-q", prompt])
        return [
            "env", "-u", "SSH_AUTH_SOCK", "-u", "GIT_ASKPASS", "-u", "SSH_ASKPASS",
            "-u", "GH_TOKEN", "-u", "GITHUB_TOKEN", "GIT_CONFIG_NOSYSTEM=1",
            f"GIT_CONFIG_GLOBAL={gitconfig}", f"GH_CONFIG_DIR={gh_config}",
            "GIT_SSH_COMMAND=/usr/bin/ssh -F /dev/null -o BatchMode=yes -o IdentitiesOnly=yes",
            *argv,
        ]

    def assert_clean_candidate(self) -> None:
        if self.git_text("status", "--porcelain", cwd=self.candidate):
            raise SyncError("Candidate worktree is not clean")
        for sentinel in ("MERGE_HEAD", "CHERRY_PICK_HEAD"):
            active = self.git("rev-parse", "--verify", sentinel, cwd=self.candidate, check=False)
            if active.returncode == 0:
                raise SyncError(f"Candidate still has an active {sentinel}")

    def assert_merged_candidate(self) -> None:
        assert self.receipt.upstream_sha and self.receipt.fork_main_sha
        self.assert_clean_candidate()
        for label, sha in (("fork/main", self.receipt.fork_main_sha), ("upstream/main", self.receipt.upstream_sha)):
            res = self.git("merge-base", "--is-ancestor", sha, "HEAD", cwd=self.candidate, check=False)
            if res.returncode:
                raise SyncError(f"Candidate HEAD does not contain {label} ({sha[:10]})")

    def run_local_gates(self) -> None:
        self.remaining_seconds()
        self.assert_merged_candidate()
        assert self.receipt.fork_main_sha
        added = self.git(
            "diff", "--name-only", "--diff-filter=AR",
            f"{self.receipt.fork_main_sha}..HEAD", "--", "server/migrations/",
            cwd=self.candidate, check=False,
        )
        self.receipt.new_migrations = sorted(line.strip() for line in added.stdout.splitlines() if line.strip())
        migrations_dir = self.candidate / "server" / "migrations"
        if migrations_dir.is_dir():
            errors = check_migration_files(
                migrations_dir,
                new_migrations=self.receipt.new_migrations,
                baseline_9xxx=self._baseline_9xxx,
            )
            if errors:
                raise SyncError("Migration integrity check failed: " + "; ".join(errors))
        for script in self.config.local_fork_tests:
            if not (self.candidate / script).is_file():
                raise SyncError(f"Required local fork test is missing: {script}")
            res = self.runner(["bash", script], self.candidate, False)
            if res.returncode:
                append_run_log(self.config.state_root, self.receipt.run_id, f"local gate {script}", res)
                raise SyncError(f"Local fork gate failed: {script} (exit {res.returncode})")

    def publish_and_verify_pr(self) -> None:
        for round_idx in range(self.config.max_ci_rounds):
            self.run_local_gates()
            candidate_sha = self.git_text("rev-parse", "HEAD", cwd=self.candidate)
            self.receipt.candidate_sha = candidate_sha
            # Never push to main and never force-push.
            self.git("push", "fork", f"HEAD:refs/heads/{self.receipt.candidate_branch}", cwd=self.candidate)
            self._ensure_pull_request()
            try:
                run = wait_for_ci(
                    self.runner, self.config.fork_repo, self.receipt.candidate_branch, candidate_sha,
                    min(self.config.ci_timeout_seconds, self.remaining_seconds()), self.config.ci_poll_seconds,
                    sleeper=self.sleeper, monotonic=self.monotonic,
                )
            except CIFailedError as exc:
                self.receipt.ci_run_url = exc.run.get("url")
                can_fix = (
                    round_idx + 1 < self.config.max_ci_rounds
                    and exc.run.get("conclusion") in {"failure", "timed_out"}
                )
                if not can_fix:
                    raise
                if not self._delegate_ci_fix(candidate_sha, exc.run):
                    raise
                continue
            self.receipt.ci_run_url = run.get("url")
            return
        raise SyncError("CI did not stabilize within max_ci_rounds")

    def _ensure_pull_request(self) -> None:
        if self.receipt.pr_url:
            return
        existing = self.runner([
            "gh", "pr", "list", "--repo", self.config.fork_repo,
            "--head", self.receipt.candidate_branch, "--state", "open",
            "--json", "url",
        ], self.candidate, False)
        if existing.returncode == 0:
            try:
                rows = json.loads(existing.stdout or "[]")
            except json.JSONDecodeError:
                rows = []
            if rows and rows[0].get("url"):
                self.receipt.pr_url = str(rows[0]["url"])
                return
        day = datetime.strptime(self.receipt.run_id[:8], "%Y%m%d").date().isoformat()
        title = f"sync: merge upstream main ({(self.receipt.upstream_sha or '')[:10]}) [{day}]"
        body = self._pr_body()
        created = self.runner([
            "gh", "pr", "create", "--repo", self.config.fork_repo,
            "--base", "main", "--head", self.receipt.candidate_branch,
            "--title", title, "--body", body,
        ], self.candidate, True)
        self.receipt.pr_url = created.stdout.strip().splitlines()[-1].strip()

    def _pr_body(self) -> str:
        lines = [
            "## Automated weekly upstream sync",
            "",
            f"- **Upstream:** `multica-ai/multica@main` (`{self.receipt.upstream_sha}`)",
            f"- **Fork baseline:** `Git-on-my-level/multica@main` (`{self.receipt.fork_main_sha}`)",
            f"- **Divergence at sync start:** {self.receipt.behind_count} behind, {self.receipt.ahead_count} ahead",
            "",
            "> [!IMPORTANT]",
            "> **Merge with a merge commit (do NOT squash).** Squashing leaves GitHub showing the fork behind upstream (`FORK.md`).",
            "> Merging to `main` triggers `multica-01` auto-deploy + Postgres migrations within 1 hour.",
            "",
        ]
        if self.receipt.new_migrations:
            lines.append(f"### New SQL migrations ({len(self.receipt.new_migrations)})")
            lines.extend(f"- `{path}`" for path in self.receipt.new_migrations)
        else:
            lines.append("### New SQL migrations\nNone.")
        return "\n".join(lines) + "\n"

    def _collect_failed_ci_excerpt(self, run_id: int, *, budget: int = 12000) -> str:
        """Collect per-job error excerpts so aggregator footers don't hide real failures."""
        jobs_res = self.runner(
            ["gh", "run", "view", str(run_id), "--repo", self.config.fork_repo, "--json", "jobs"],
            self.candidate, False,
        )
        failed_jobs: list[dict[str, Any]] = []
        if jobs_res.returncode == 0 and jobs_res.stdout.strip():
            try:
                all_jobs = json.loads(jobs_res.stdout).get("jobs") or []
                failed_jobs = [
                    j for j in all_jobs
                    if j.get("conclusion") in {"failure", "timed_out"} and j.get("databaseId")
                ]
            except (json.JSONDecodeError, TypeError, AttributeError):
                failed_jobs = []
        leaf_jobs = [j for j in failed_jobs if j.get("name") not in AGGREGATOR_CI_JOBS]
        target_jobs = leaf_jobs or failed_jobs
        if target_jobs:
            per_job = max(800, budget // min(len(target_jobs), 8))
            sections: list[str] = [
                "Failed jobs: " + ", ".join(str(j.get("name") or j.get("databaseId")) for j in target_jobs)
            ]
            for job in target_jobs[:8]:
                jid = job["databaseId"]
                jname = str(job.get("name") or jid)
                jlog = self.runner(
                    ["gh", "api", f"repos/{self.config.fork_repo}/actions/jobs/{jid}/logs"],
                    self.candidate, False,
                )
                raw = jlog.stdout or jlog.stderr or ""
                if not raw:
                    continue
                lines = raw.splitlines()
                matched = [ln for ln in lines if CI_ERROR_LINE_RE.search(ln)]
                snippet_lines = (matched[-30:] if matched else lines[-30:])
                snippet = "\n".join(snippet_lines)[-per_job:].strip()
                sections.append(f"=== {jname} ===\n{snippet}")
            combined = "\n\n".join(sections)
            append_run_log(
                self.config.state_root, self.receipt.run_id,
                f"ci failed summary {run_id}", Result(0, combined, ""),
                tail_chars=budget,
            )
            if len(sections) > 1:
                return combined[:budget].strip()

        logs = self.runner(
            ["gh", "run", "view", str(run_id), "--repo", self.config.fork_repo, "--log-failed"],
            self.candidate, False,
        )
        append_run_log(self.config.state_root, self.receipt.run_id, f"ci failed log {run_id}", logs)
        return (logs.stdout or logs.stderr)[-budget:].strip()

    def _find_destructive_migrations(self) -> list[str]:
        flagged: list[str] = []
        for rel in self.receipt.new_migrations:
            if not rel.endswith(".up.sql"):
                continue
            path = self.candidate / rel
            if not path.is_file():
                continue
            text = path.read_text(encoding="utf-8", errors="replace")
            if DESTRUCTIVE_SQL_RE.search(text):
                flagged.append(Path(rel).name)
        return flagged

    def _codex_review_clean(self, candidate_sha: str) -> tuple[bool, str]:
        if not self.receipt.pr_url:
            return False, "no PR URL"
        pr_num = self.receipt.pr_url.rstrip("/").split("/")[-1]
        if not pr_num.isdigit():
            return False, f"unparseable PR number in {self.receipt.pr_url}"
        deadline = self.monotonic() + min(self.config.codex_review_timeout_seconds, self.remaining_seconds())
        while True:
            res = self.runner(
                ["gh", "api", f"repos/{self.config.fork_repo}/issues/{pr_num}/comments?per_page=100"],
                self.candidate, False,
            )
            if res.returncode != 0:
                return False, "could not read PR comments for Codex review"
            try:
                comments = json.loads(res.stdout or "[]")
            except json.JSONDecodeError:
                return False, "unreadable PR comments JSON"
            latest_state: dict[str, Any] | None = None
            for comment in comments:
                if not isinstance(comment, dict):
                    continue
                user = comment.get("user")
                if not isinstance(user, dict):
                    continue
                if user.get("type") != "Bot" or user.get("login") not in CODEX_REVIEW_BOT_LOGINS:
                    continue
                body = str(comment.get("body") or "")
                match = CODEX_STATE_RE.search(body)
                if match:
                    try:
                        parsed = json.loads(match.group(1))
                        cr = parsed.get("code_review") if isinstance(parsed, dict) else None
                        if isinstance(cr, dict):
                            latest_state = cr
                    except json.JSONDecodeError:
                        continue
            if latest_state and latest_state.get("commit_sha") == candidate_sha:
                status = latest_state.get("status")
                if status == "completed":
                    if latest_state.get("has_unresolved_findings") is False:
                        return True, "clean"
                    return False, "Codex review reported unresolved findings"
                if status != "running":
                    return False, f"Codex review status={status}"
            if self.monotonic() >= deadline:
                return False, "Codex review did not complete cleanly for candidate SHA"
            self.sleeper(min(self.config.ci_poll_seconds, max(0, deadline - self.monotonic())))

    def _maybe_auto_merge(self) -> bool:
        assert self.receipt.candidate_sha
        if not self.receipt.pr_url:
            self.receipt.auto_merge_skipped_reason = "missing PR URL"
            return False
        destructive = self._find_destructive_migrations()
        if destructive:
            self.receipt.auto_merge_skipped_reason = (
                "destructive SQL migration requires review: " + ", ".join(destructive[:4])
            )
            return False
        ok, reason = self._codex_review_clean(self.receipt.candidate_sha)
        if not ok:
            self.receipt.auto_merge_skipped_reason = reason
            return False
        merge_res = self.runner([
            "gh", "pr", "merge", self.receipt.pr_url,
            "--repo", self.config.fork_repo,
            "--merge", "--delete-branch",
            "--match-head-commit", self.receipt.candidate_sha,
        ], self.candidate, False)
        if merge_res.returncode != 0:
            detail = (merge_res.stderr or merge_res.stdout).strip().splitlines()
            self.receipt.auto_merge_skipped_reason = (
                "gh pr merge failed: " + (detail[-1] if detail else f"exit {merge_res.returncode}")
            )
            return False
        return True

    def _delegate_ci_fix(self, failed_sha: str, run: dict[str, Any]) -> bool:
        run_id = run.get("databaseId")
        excerpt = ""
        if run_id is not None:
            excerpt = self._collect_failed_ci_excerpt(int(run_id))
        prompt = f"""CI failed for Multica upstream sync candidate {failed_sha} ({run.get("url") or "no url"}).
Work only in: {self.candidate}. Do not modify any other checkout or worktree.
Do not push to any remote, do not merge PRs, and do not modify .github/workflows/*, .github/ci-paths.json, scripts/ci-scope.mjs, or fork contract tests (scripts/install-fork.test.sh, scripts/selfhost-fork-env.test.sh).
Preserve all 9xxx SQL migrations and FORK.md contracts.
Fix the root cause of the CI failures and commit a clean fix commit on HEAD.

Failed CI log excerpt:
{excerpt or "(no failed log output captured; inspect the candidate and run the failing checks)"}"""
        self._delegate_with_retries(
            base_prompt=prompt,
            heading=f"ci-fix {failed_sha[:10]}",
            failure_message=f"Hermes delegation failed while fixing CI for {failed_sha}",
        )
        new_sha = self.git_text("rev-parse", "HEAD", cwd=self.candidate)
        if new_sha == failed_sha:
            return False
        self.assert_merged_candidate()
        changed = self.git_text(
            "diff", "--name-only", "--no-renames", f"{failed_sha}..{new_sha}", cwd=self.candidate,
        ).splitlines()
        touched_gates = _touches_protected_gates(changed)
        if touched_gates:
            raise SyncError(
                "CI-fix delegation modified protected qualification gates: " + ", ".join(touched_gates)
            )
        return True


def _is_gateway_draining(result: Result) -> bool:
    output = f"{result.stdout}\n{result.stderr}".lower()
    return result.returncode != 0 and ("gateway draining" in output or "service_draining" in output)


def _unsupported_yolo(result: Result) -> bool:
    output = f"{result.stdout}\n{result.stderr}".lower()
    return "--yolo" in output and any(marker in output for marker in (
        "unrecognized argument", "unknown option", "unknown flag", "no such option", "unexpected argument",
    ))


def parse_args(argv: Sequence[str] | None = None) -> argparse.Namespace:
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)
    run = commands.add_parser("run", help="Merge upstream/main, verify CI, and open a review-gated PR")
    run.add_argument("--state-root", type=Path, default=DEFAULT_STATE_ROOT)
    run.add_argument("--upstream-url", default=UPSTREAM_URL)
    run.add_argument("--fork-url", default=FORK_URL)
    run.add_argument("--fork-repo", default=FORK_REPO)
    run.add_argument("--ci-timeout-seconds", type=int, default=60 * 60)
    run.add_argument("--ci-poll-seconds", type=int, default=30)
    run.add_argument("--model", default=None)
    run.add_argument("--provider", default=None)
    run.add_argument("--max-turns", type=int, default=None)
    run.add_argument("--max-delegation-attempts", type=int, default=3)
    run.add_argument("--notify-cmd", type=Path, default=None)
    run.add_argument("--auto-merge", action="store_true",
                     help="Merge with a merge commit when CI is green, Codex review is clean, and no destructive SQL migrations were added")
    install = commands.add_parser("install", help="Copy units and script without enabling anything")
    install.add_argument("--unit-dir", type=Path, default=DEFAULT_UNIT_DIR)
    install.add_argument("--lib-dir", type=Path, default=DEFAULT_LIB_DIR)
    commands.add_parser("check-install", help="Fail unless the installed timer and notifier are healthy")
    return parser.parse_args(argv)


def main(argv: Sequence[str] | None = None) -> int:
    args = parse_args(argv)
    if args.command == "install":
        install_files(args.unit_dir, args.lib_dir)
        return 0
    runner = CommandRunner()
    if args.command == "check-install":
        failures = check_install(runner)
        for failure in failures:
            print(failure, file=sys.stderr)
        return 1 if failures else 0
    config = Config(
        state_root=args.state_root, upstream_url=args.upstream_url,
        fork_url=args.fork_url, fork_repo=args.fork_repo,
        ci_timeout_seconds=args.ci_timeout_seconds, ci_poll_seconds=args.ci_poll_seconds,
        model=args.model, provider=args.provider, max_turns=args.max_turns,
        max_delegation_attempts=args.max_delegation_attempts, notify_cmd=args.notify_cmd,
        auto_merge=args.auto_merge,
    )
    now = datetime.now(UTC)
    run_id = now.strftime("%Y%m%d-%H%M%S")
    receipt = Receipt(run_id=run_id, candidate_branch=f"sync/upstream-{run_id}")
    sync = MulticaUpstreamSync(config, receipt, runner=runner)
    try:
        write_report(config.state_root, receipt)
        sync.run()
    except Exception as exc:
        receipt.status = "failed"
        receipt.error = str(exc)
        write_report(config.state_root, receipt)
        send_notification(config.notify_cmd, config.state_root, receipt)
        print(f"Multica upstream sync failed: {exc}", file=sys.stderr)
        return 1
    write_report(config.state_root, receipt)
    send_notification(config.notify_cmd, config.state_root, receipt)
    if receipt.status == "unchanged":
        print("Fork main already contains upstream/main; no PR opened")
        return 0
    print(f"Multica sync PR ready: {receipt.pr_url} ({receipt.candidate_sha})")
    return 0


if __name__ == "__main__":
    sys.exit(main())
