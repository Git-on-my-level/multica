# Upstream sync and detached gateway audit

On 2026-12-12 at 04:31 UTC, GitHub reported [sync #115](https://github.com/Git-on-my-level/multica/pull/115) and [gateway cleanup #101](https://github.com/Git-on-my-level/multica/pull/101) as open and mergeable. The paginated file lists contained 131 and 12 files respectively, with no common path. No conflict resolution is needed for these revisions.

| Revision | Commit |
| --- | --- |
| main | `a66daf5ebad5d73370647500a2d15d757b310d79` |
| #115 | `356a760d4414dfc553162b9246335d86d30a684e` |
| #101 | `fc023c58ed56d3c3b190d06133da576a39ea8bde` |

Each pair passed `git merge-tree --write-tree --name-only <left> <right>` with exit 0 and no conflicting paths. The result covers Git integration only. Neither an actual merge nor a combined runtime test was performed.

## Detached gateway recovery

The [Linux fixture](https://github.com/Git-on-my-level/multica/blob/fc023c58ed56d3c3b190d06133da576a39ea8bde/server/pkg/agent/hermes_gateway_reap_linux_test.go#L104-L199) covers normal stop, failure, cancellation, an unrelated active process, a descendant forking after leader exit and PID reuse.

One decision remains for an interrupted PID record write. The [reader](https://github.com/Git-on-my-level/multica/blob/fc023c58ed56d3c3b190d06133da576a39ea8bde/server/pkg/agent/hermes_gateway_reap_linux.go#L92-L110) treats every JSON decode failure as a legacy record. A truncated object and a legacy bare integer therefore both leave cleanup to the CLI. If the CLI reports success without stopping the detached owner, that path has no confirmed cleanup. This is a source-level scenario. No orphan was observed.

For a follow-up Linux test, pass a temporary home with a bare integer, a truncated object, a different home, and a missing PID file. Verify the legacy and missing cases leave control with the CLI. Require an explicit diagnostic for invalid structured data if the owner adopts that policy. All four cases should leave unrelated workers untouched. The audit launched no gateway and sent no process signals.
