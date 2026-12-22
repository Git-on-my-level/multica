#!/usr/bin/env node
// Moves host-pinned agents to runtime_selector pools, and back.
//
// Nothing is written without --apply. All reads and writes go through the
// `multica` CLI, so the operator's own login, permissions and server-side
// validation apply.
//
//   node scripts/ops/migrate-runtime-selectors.mjs migrate --targets targets.json
//   node scripts/ops/migrate-runtime-selectors.mjs migrate --targets targets.json --snapshot before.json --apply
//   node scripts/ops/migrate-runtime-selectors.mjs rollback --snapshot before.json --apply
//
// targets.json lists the agents to move. The provider is taken from the
// runtime each agent is pinned to now:
//   [{ "agent_id": "<uuid>", "requires": ["linux"], "priority_order": ["worker_vm"] }]
//
// Every target is checked before the first write, and one bad target stops the
// run. The snapshot is written before the first update and never overwritten.
// Rollback restores the exact runtime_id it recorded; it skips an agent that is
// already back and refuses one whose binding someone changed since.
//
// Options: --profile, --server-url and --workspace-id are passed to the CLI;
// --cli <path> selects the executable (default: multica).
//
// Exit codes: 0 done, 1 a target was refused or an update failed, 2 bad usage.

import { execFileSync } from "node:child_process";
import { readFileSync, writeFileSync } from "node:fs";
import { pathToFileURL } from "node:url";
import { isDeepStrictEqual, parseArgs } from "node:util";

const SNAPSHOT_VERSION = 1;
const UUID = /^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$/i;

class UsageError extends Error {}

// Mirrors service.NormalizeRuntimeSelector, so the stored selector can be
// compared with the one this script asked for.
export function buildSelector(provider, target) {
  const tags = (list) => [...new Set((list ?? []).map((tag) => tag.trim().toLowerCase()).filter(Boolean))];
  return {
    provider: provider.trim().toLowerCase(),
    requires: tags(target.requires).sort(),
    priority_order: tags(target.priority_order),
  };
}

function sameSelector(stored, wanted) {
  return stored != null && isDeepStrictEqual(buildSelector(stored.provider ?? "", stored), wanted);
}

export function poolMembers(selector, workspaceId, runtimes) {
  return runtimes.filter(
    (rt) =>
      rt.workspace_id === workspaceId &&
      rt.provider === selector.provider &&
      selector.requires.every((tag) => (rt.capabilities ?? []).includes(tag)),
  );
}

// Returns the change for one target, or the reason it must not be made.
export function planTarget(target, agent, runtimes) {
  if (agent.archived_at) return { error: "agent is archived" };
  if (agent.runtime_selector) return { error: "agent already uses runtime_selector" };
  if (!agent.runtime_id) return { error: "agent is not pinned to a runtime" };
  const current = runtimes.find((rt) => rt.id === agent.runtime_id);
  if (!current) return { error: `pinned runtime ${agent.runtime_id} is not visible to you` };
  const selector = buildSelector(current.provider, target);
  const pool = poolMembers(selector, agent.workspace_id, runtimes);
  if (!pool.includes(current)) return { error: `selector excludes the runtime the agent uses now (${current.name})` };
  if (pool.length < 2) return { error: "selector matches no runtime besides the current one" };
  return {
    entry: {
      agent_id: agent.id,
      agent_name: agent.name,
      workspace_id: agent.workspace_id,
      runtime_id: agent.runtime_id,
      runtime_selector: selector,
    },
    pool,
  };
}

export function planRollback(entry, agent) {
  if (!agent.runtime_selector && agent.runtime_id === entry.runtime_id) return { skip: "already on its original runtime" };
  if (agent.runtime_id || !sameSelector(agent.runtime_selector, entry.runtime_selector)) {
    return { error: "binding changed since the migration; restore it by hand" };
  }
  return {};
}

function readTargets(path) {
  const targets = JSON.parse(readFileSync(path, "utf8"));
  if (!Array.isArray(targets) || targets.length === 0) throw new UsageError("targets must be a non-empty array");
  const isTags = (v) => v === undefined || (Array.isArray(v) && v.every((tag) => typeof tag === "string"));
  const seen = new Set();
  for (const target of targets) {
    const id = target?.agent_id;
    if (typeof id !== "string" || !UUID.test(id)) throw new UsageError(`agent_id must be a full UUID, got ${JSON.stringify(id)}`);
    if (seen.has(id.toLowerCase())) throw new UsageError(`agent ${id} is listed twice`);
    seen.add(id.toLowerCase());
    if (!isTags(target.requires) || !isTags(target.priority_order)) {
      throw new UsageError(`agent ${id}: requires and priority_order must be arrays of strings`);
    }
    const unknown = Object.keys(target).filter((key) => !["agent_id", "requires", "priority_order"].includes(key));
    if (unknown.length > 0) throw new UsageError(`agent ${id}: unknown field ${unknown.join(", ")}`);
  }
  return targets;
}

function readSnapshot(path) {
  const snapshot = JSON.parse(readFileSync(path, "utf8"));
  if (snapshot?.version !== SNAPSHOT_VERSION || !Array.isArray(snapshot.agents)) {
    throw new UsageError(`${path} is not a version ${SNAPSHOT_VERSION} snapshot`);
  }
  return snapshot;
}

function createCli(values) {
  const common = ["profile", "server-url", "workspace-id"].flatMap((name) => (values[name] ? [`--${name}`, values[name]] : []));
  return (...args) =>
    JSON.parse(
      execFileSync(values.cli, [...args, ...common, "--output", "json"], {
        encoding: "utf8",
        maxBuffer: 64 * 1024 * 1024,
        stdio: ["ignore", "pipe", "inherit"],
      }),
    );
}

function reportErrors(errors) {
  for (const line of errors) console.error(`REFUSED  ${line}`);
  console.error("Nothing was changed.");
  return 1;
}

function migrate(values, cli) {
  if (!values.targets) throw new UsageError("migrate needs --targets");
  if (values.apply && !values.snapshot) throw new UsageError("migrate --apply needs --snapshot <new file>");
  const targets = readTargets(values.targets);
  const runtimes = cli("runtime", "list");
  const entries = [];
  const errors = [];
  for (const target of targets) {
    const agent = cli("agent", "get", target.agent_id);
    const { entry, pool, error } = planTarget(target, agent, runtimes);
    if (error) {
      errors.push(`${agent.name} (${agent.id}): ${error}`);
      continue;
    }
    entries.push(entry);
    console.log(`${entry.agent_name} (${entry.agent_id})`);
    console.log(`  from runtime_id       ${entry.runtime_id}`);
    console.log(`  to   runtime_selector ${JSON.stringify(entry.runtime_selector)}`);
    for (const rt of pool) {
      console.log(`  pool ${rt.id} ${rt.name} [${rt.status}, ${rt.visibility}${rt.profile_id ? ", custom profile" : ""}]`);
    }
  }
  if (errors.length > 0) return reportErrors(errors);
  if (!values.apply) {
    console.log(`Dry run: ${entries.length} agent(s) would move. Pass --snapshot <new file> --apply to change them.`);
    return 0;
  }
  const snapshot = { version: SNAPSHOT_VERSION, created_at: new Date().toISOString(), agents: entries };
  writeFileSync(values.snapshot, `${JSON.stringify(snapshot, null, 2)}\n`, { flag: "wx", mode: 0o600 });
  for (const entry of entries) {
    const updated = cli("agent", "update", entry.agent_id, "--runtime-selector", JSON.stringify(entry.runtime_selector));
    if (updated.runtime_id || !sameSelector(updated.runtime_selector, entry.runtime_selector)) {
      throw new Error(`${entry.agent_name}: the server did not store the requested selector`);
    }
    console.log(`MOVED    ${entry.agent_name} (${entry.agent_id})`);
  }
  console.log(`Undo with: rollback --snapshot ${values.snapshot} --apply`);
  return 0;
}

function rollback(values, cli) {
  if (!values.snapshot) throw new UsageError("rollback needs --snapshot");
  const pending = [];
  const errors = [];
  for (const entry of readSnapshot(values.snapshot).agents) {
    const { skip, error } = planRollback(entry, cli("agent", "get", entry.agent_id));
    const label = `${entry.agent_name} (${entry.agent_id})`;
    if (error) errors.push(`${label}: ${error}`);
    else if (skip) console.log(`SKIP     ${label}: ${skip}`);
    else {
      pending.push(entry);
      console.log(`${label}\n  back to runtime_id ${entry.runtime_id}`);
    }
  }
  if (!values.apply) {
    for (const line of errors) console.error(`REFUSED  ${line}`);
    console.log(`Dry run: ${pending.length} agent(s) would be restored. Pass --apply to change them.`);
    return errors.length > 0 ? 1 : 0;
  }
  // One agent that cannot be restored must not hold back the others.
  for (const entry of pending) {
    const label = `${entry.agent_name} (${entry.agent_id})`;
    try {
      const updated = cli("agent", "update", entry.agent_id, "--runtime-id", entry.runtime_id);
      if (updated.runtime_id !== entry.runtime_id || updated.runtime_selector) {
        throw new Error("the server did not store the original runtime_id");
      }
      console.log(`RESTORED ${label}`);
    } catch (error) {
      errors.push(`${label}: ${error.message}`);
    }
  }
  for (const line of errors) console.error(`FAILED   ${line}`);
  return errors.length > 0 ? 1 : 0;
}

export function main(argv) {
  let parsed;
  try {
    parsed = parseArgs({
      args: argv,
      allowPositionals: true,
      options: {
        targets: { type: "string" },
        snapshot: { type: "string" },
        apply: { type: "boolean", default: false },
        cli: { type: "string", default: "multica" },
        profile: { type: "string" },
        "server-url": { type: "string" },
        "workspace-id": { type: "string" },
      },
    });
    const { positionals, values } = parsed;
    const command = { migrate, rollback }[positionals[0]];
    if (!command || positionals.length !== 1) throw new UsageError("expected one command: migrate or rollback");
    return command(values, createCli(values));
  } catch (error) {
    console.error(error.message);
    return error instanceof UsageError || error.code?.startsWith("ERR_PARSE_ARGS") ? 2 : 1;
  }
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  process.exitCode = main(process.argv.slice(2));
}
