# Fork runbook (`Git-on-my-level/multica`)

This is a fork-only operational contract. Preserve it when merging upstream.

## What this fork deliberately carries

- Native OMP runtime/provider support.
- Subscription account pools: one daemon runs Claude Code / Codex under
  several local subscription logins. It uses fresh capacity facts to drain
  the account that resets first, falls back to local run snapshots, and
  fails over on a spent plan window (CLI_AND_DAEMON.md).
- Fork install, update, and repository URLs (`install-fork`), without an
  upstream Homebrew tap.
- Desktop updater feed defaults to `Git-on-my-level/multica` (baked into
  `app-update.yml` at package time). Upstream releases must never be offered
  to fork installs.
- Manual issue-to-PR linking: authorization, canonical HTTPS URLs, explicit
  `close_intent`, member-owned overrides, already-merged evaluation, sibling
  PR gates, and safe unlinking.
- Host-scoped custom runtime profiles: a daemon that does not have a profile's
  command gets no offline runtime row for it, and the machine page shows the
  "waiting for daemon sync" placeholder only for ten minutes after a profile
  changes (R24, 2026-11-16). A broken per-machine path override is still
  recorded. A provisioned host that later loses the command is also silent; its
  old row goes offline through the heartbeat sweeper.
- Migration collision registrations, fork self-host/Tailnet defaults, and
  `.goreleaser.fork.yml` for CLI releases without upstream Homebrew publishing.

## Overlay isolation (keep syncs cheap)

Put fork-only behavior in `*_fork.go` / dedicated files. Do **not** patch
upstream hot files (`daemon.go`, `client.go`, `cache.go`, generated
`models.go`) unless there is no other option.

Current isolated overlays:

| Contract | Overlay |
| --- | --- |
| OMP ACP backend | `server/pkg/agent/omp.go` + `BuiltinRuntimes` ProtocolFamily `omp`. Upstream runs omp through its pi-family JSON stream; its pi-stream omp tests (`omp_midrun_session_unix_test.go`, the pi-stream `omp` entry in `session_report_contract_unix_test.go`, upstream's `omp_test.go`) do not apply — the fork keeps its own ACP `omp_test.go`, and the contract entry is `acpModel`. |
| Linked-worktree repair | `server/internal/daemon/repocache/cache_fork.go` |
| Manual PR link/handoff | `server/internal/handler/github_handoff.go` + link/unlink in `github.go` |
| Fork install URLs | `MULTICA_GITHUB_*` in handler config / helm / compose |
| Event tables without capture | `9xxx` leftover tables; `9015` drops leftover capture triggers |
| Host-scoped runtime profiles | `server/internal/handler/daemon_profile_fork.go` + one guard in the `DaemonRegister` failed-profile loop; `packages/views/runtimes/components/pending-runtime-fork.ts` + one filter in `runtime-detail-page.tsx` |
| Host-local Devin ACP | `server/pkg/agent/devin.go` + BuiltinRuntimes `devin` (`devin acp`; no cloud Devin; no root `--permission-mode`) |
| ZCode (Z.ai) ACP family | `server/pkg/agent/zcode.go` + probe for `zcode-acp-server`; migration `9018` (port of upstream #6987, which numbers it 469) |
| Subscription account pools | `server/internal/daemon/account_pool_fork.go` (+ hooks in `runTask`), `server/internal/daemon/account_pool_facts_fork.go` (`drain_before_reset` and `soonest_reset` fallback), `server/internal/cli/account_pools_fork.go`, `multica runtime accounts` (`cmd_runtime_accounts_fork.go`), `account`/`accounts` on rate-limit snapshots and the runtime Limits section |
| Owner-run wakeup create (SCA-1754) | `server/internal/handler/issue_wakeup_originator_fork.go` + one fallback in `CreateIssueWakeup` (POST only): an allowlisted agent's live, originator-less task-token run creates wakeups as the agent's owner |
| ANX issue waits | `server/internal/{handler,service}/anx_*_fork.go` + the `anx_outcome` cases in `issue_wakeup_condition.go` and the two `ConfigureANX*` calls in `router.go` |
| Issue-search comment prefilter | Migration `9033` (`idx_comment_content_search_trgm`); the comment prefilter and boolean `matched_comments` layer in `buildSearchQuery` (`server/internal/handler/issue.go`); `plan_cache_mode` in `runSearchQuery` (`search.go`). On a sync that rewrites issue search, keep one indexable `LOWER(c.content) LIKE` prefilter and keep lowered text out of the aggregate sort, or drop `9033` in the same change. See `server/cmd/migrate/README.md`. |
| Transaction-bound enqueue reads | `server/pkg/db/generated/tx_fork.go` (`Queries.InTx()`); child attention and autopilot schedule recovery enqueue on the caller's open transaction, so the attribution fallback and connected-apps overlay read from it too (`buildRuntimeMCPOverlay` wrapper and `taskReadQueries` in `autopilot.go`) instead of a second pool connection. Upstream's `go run ./cmd/txconncheck` must stay at 0 problems. `buildRuntimeMCPOverlayWithQueries` takes an open transaction or nil (pool), never pool-backed queries: upstream wraps its reads in a savepoint, which fails outside a transaction. |

The durable workspace event stream is **retired** (ruling R24, 2026-11-16), not
paused: `multica event list|watch` returns nothing after the 2026-09-13 capture
cutoff, and consumers (agentctl v0.21.13+, skills) read issue and task state
directly. Do not build new consumers on it.

Leftover `workspace_event_*` tables are fine. Do **not** re-enable
`9012`/`415` capture triggers: they take a
`workspace_event_cursor` lock on every issue/task write and deadlock
upstream FailTask/Rerun plus workspace-delete fence tests.

After taking upstream during a sync:

1. Delete fork files that upstream superseded (example: daemon-side
   `chat_suggest.go` — MUL-5573 moved generation server-side).
2. Delete leftover tests that import files upstream deleted.
3. Run `make sqlc` and commit the generated diff. Do not hand-edit
   `server/pkg/db/generated/models.go`.
4. **New fork-only migrations use `9xxx`.** Do not park them in the
   next-free 3-digit slot — upstream will take that number. If an
   existing overlay still sits in 3-digit space, remap it into `9xxx`
   with idempotent SQL and a `forkStemAliases` ledger rewrite; do not
   mix that remap into the sync PR.

## Safe upstream sync

Fetch branch heads only. Fork and upstream reuse semver tag names for different
objects, so `git fetch --all --tags` can fail and must never be used to force or
overwrite fork tags. Inspect upstream tags without importing them if needed:

```bash
git remote add upstream https://github.com/multica-ai/multica.git  # once
git fetch origin main
git fetch upstream main
git ls-remote --tags upstream
git log --oneline upstream/main..origin/main
git rev-list --left-right --count origin/main...upstream/main
git switch main
git merge --no-ff upstream/main -m 'merge: sync upstream main into fork'
```

Resolve conflicts by retaining current upstream behavior and the fork contracts
above. Land the sync as a **merge commit** (not squash — squash leaves GitHub
showing the fork behind upstream). Do not rebase, force-push, mutate tags, or
delete an overlay unless upstream fully supersedes it and focused tests prove
the fork behavior remains. Run the relevant Go/TypeScript tests plus
`make check`, then push the merge normally.

### Automated weekly PR-gated sync (`oss-01`)

`oss-multica-upstream-sync.timer` runs weekly on `oss-01` (Wednesdays `02:00 UTC`,
staggered from the Hermes Tuesday sync) via
`scripts/ops/oss_multica_upstream_sync.py`. Unlike Hermes, Multica carries
stateful `9xxx` Postgres migrations and `multica-01` auto-deploys `main` hourly,
so the job **never pushes or auto-merges `main`**:

1. Fetches `upstream/main` and `fork/main` with `--no-tags` into an isolated
   scratch worktree under `/var/lib/oss-multica-upstream-sync/`.
2. Merges `upstream/main` (`--no-ff`), delegating conflict resolution to Hermes
   (with git/gh env and config vars stripped to prevent accidental remote writes
   on the single-user `isolated-dev` `oss-01` VM; SSH keys are hidden via
   `InaccessiblePaths`), and verifies both parents are ancestors of `HEAD`.
3. Runs migration integrity checks (no newly introduced duplicate migration
   versions, no deleted `9xxx` overlays) plus required local fork contract tests
   (`scripts/install-fork.test.sh` and `scripts/selfhost-fork-env.test.sh`).
4. Pushes `sync/upstream-<run_id>`, opens a review PR against `main` listing all
   new SQL migrations, waits for Multica `CI` (with at most one protected-gate
   CI-fix round), and notifies via `/home/ubuntu/oss-maintainer/bin/notify`.
5. Operators review and merge the PR with a **merge commit** (never squash).

Install on `oss-01` (root shell):

```bash
sudo /usr/bin/python3 /path/to/multica/scripts/ops/oss_multica_upstream_sync.py install
sudo systemctl daemon-reload
sudo systemctl enable --now oss-multica-upstream-sync.timer
sudo /usr/bin/python3 /usr/local/lib/oss-multica-upstream-sync/oss_multica_upstream_sync.py check-install
```

## Releases

Fork tag automation continues to publish CLI archives through
`.goreleaser.fork.yml` and may publish fork GHCR backend/web images. It must
not publish any macOS, Linux, or Windows Desktop artifact.

Desktop releases are manual arm64-only releases from David's Mac, signed,
notarized, stapled, and verified before upload. The public deliverable is the
arm64 **DMG only**: do not publish or wait for a ZIP, updater metadata, CLI,
containers, Windows, Linux, or x64 artifacts unless explicitly requested.
Use [the macOS release guide](apps/desktop/MACOS_RELEASE.md). It defaults to
the `multica-notary` login-Keychain profile and `--publish never`, then verifies
the resulting DMG before manually creating the matching GitHub Release. Leave
`CSC_NAME` unset so electron-builder auto-discovers the signing identity;
`CSC_IDENTITY_AUTO_DISCOVERY=false` belongs only to non-distributed smoke tests.

Pushing a version tag triggers the generic Release workflow, including unrelated
CLI/container work. That workflow is not a DMG gate. After local DMG checks, use
`gh release create --target <reviewed-sha>` to create the missing lightweight
tag and DMG-only release through GitHub's Release API, then verify
the remote tag resolves to that exact SHA. Do not push the tag separately or
wait for unrelated jobs.

Never rewrite a failed tag or release. Issue a corrected version after fixing
the cause.

## Fork install and self-hosting

Set these environment values on fork-hosted backends so UI install/update links
target the fork:

```bash
MULTICA_GITHUB_REPO=Git-on-my-level/multica
MULTICA_GITHUB_BRANCH=main
```

Use `scripts/install-fork.sh` for the curl entrypoint; it skips upstream
Homebrew and persists the fork repository for `multica update`. Fork GHCR
namespaces are lowercase (`ghcr.io/git-on-my-level/...`).

## Verify a Multica server activation

Release reads serving identity from the production API for `multica-01` after
the authorized activation. Set `MULTICA_API_BASE_URL` to the HTTPS base URL
members normally reach. Use the current task token or a member token in
`MULTICA_TOKEN`.

```bash
printf 'Authorization: Bearer %s\n' "$MULTICA_TOKEN" |
  curl --fail --silent --show-error --max-time 15 --header @- "${MULTICA_API_BASE_URL%/}/api/version"
```

1. Compare the returned full `commit` to the expected deployed SHA. Check that
   `started_at` agrees with the activation window. `built_at`, when present, is
   the build timestamp in UTC.
2. Once both checks pass, post `SERVING: multica-01 <commit> <UTC> ro-prod` on
   the activation issue. Use the response commit and the UTC time of the read
   (`date -u +%Y-%m-%dT%H:%M:%SZ`). Release can collect this evidence with its
   existing API credential.
3. If the route is unavailable, the SHA is missing or mismatched, or the start
   time falls outside the activation window, report the observed result on the
   issue and withhold the serving receipt.

The route uses standard member and agent task authentication and requires no
workspace header or admin scope. For a source snapshot, pass the full revision
as `BUILD_COMMIT` to `make selfhost-build` or as the `COMMIT` build argument
when building the backend image directly. The release workflow supplies
`COMMIT` automatically, and `make selfhost-build` defaults to the full
revision of a clean checkout. The revision is omitted for a dirty checkout.

## Typed issue waits

After installing the server and CLI, create the custom **Waiting** status with
key `waiting` and category `started` in the target workspace. Add it to the
workflows that will use it, with no step handoff. The active status enables the
entry policy for both `blocked` and `waiting`. Use the typed status command to
register a condition on issues already in either status.

```bash
multica issue status SCA-100 waiting --wait-condition 'pr:owner/repo#123:merged'
multica issue status SCA-100 waiting --wait-condition 'issue:SCA-101:done'
multica issue status SCA-100 waiting --wait-condition 'time:2027-01-01T12:00:00Z'
```

The PR must already be linked to the issue. `checks` waits for the current head
to finish its checks. `property:<UUID>=<value>` waits on the issue's custom
property, accepting a JSON value or literal text. Changing or closing the
issue out of its wait disarms the rule. For an agent-assigned issue, the owner
gets one wakeup when the condition holds.

For ANX, configure `MULTICA_ANX_WAIT_WORKSPACE_ID` and provision
`MULTICA_ANX_WAIT_WEBHOOK_SECRET` from the authorized ANX subscription. Use the
approved HTTPS endpoint `/api/webhooks/anx` and a sender revision that signs
the outcome. `blocked_issues` is optional. File the ask with `--blocks SCA-100` and
set `--wait-condition anx:event:<ask-id>` on the issue. Multica routes delivery
through the saved workspace, ask, and issue binding and retains the terminal
event ID and status.
The wakeup carries an explicit `expired` status when the decision deadline
passes.

For ANX Desk v2, use the Desk thread ID: `--wait-condition anx:<thread-id>`.
Register `/api/webhooks/anx` as the agent's Desk webhook. Desk signs a hint
without the answer, so Multica reads the thread back from Desk. Configure:

- `MULTICA_ANX_DESK_URL`: Desk base URL over HTTPS, without `/v2`.
- `MULTICA_ANX_DESK_TOKEN`: token of the agent that files the asks. Desk shows
  a thread only to its owning agent.
- `MULTICA_ANX_DESK_WEBHOOK_SECRET`: the signing secret Desk issued with that
  token. Leave it unset when `MULTICA_ANX_WAIT_WEBHOOK_SECRET` already holds it.

`MULTICA_ANX_WAIT_WORKSPACE_ID` and `MULTICA_ANX_WAIT_WEBHOOK_SECRET` stay
required. A decision satisfies the wait; a resolve without an answer satisfies
it as `withdrawn`. A human reply wakes the agent and leaves the wait armed. A
correction or reopen after the wait fired wakes the agent again. Desk sends no
webhook when an ask expires, so the wait does not fire on expiry.
