import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { existsSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { fileURLToPath } from "node:url";
import test from "node:test";

const script = fileURLToPath(new URL("./migrate-runtime-selectors.mjs", import.meta.url));
const id = (n) => `00000000-0000-4000-8000-${String(n).padStart(12, "0")}`;
const [ALPHA, BETA, MAC, VM1, VM2] = [1, 2, 11, 12, 13].map(id);

// A stand-in for the CLI: state lives in a JSON file, updates follow the
// server's rule that a pin and a selector replace each other.
const fakeCli = `#!${process.execPath}
const fs = require("node:fs");
const state = JSON.parse(fs.readFileSync(process.env.FAKE_STATE, "utf8"));
const args = process.argv.slice(2);
const option = (name) => (args.includes(name) ? args[args.indexOf(name) + 1] : undefined);
let out;
if (args[0] === "runtime") out = state.runtimes;
else {
  out = state.agents.find((agent) => agent.id === args[2]);
  if (args[1] === "update") {
    state.writes.push(args.slice(2, 5));
    if (state.failUpdatesFor === out.id) { fs.writeFileSync(process.env.FAKE_STATE, JSON.stringify(state)); process.exit(1); }
    const selector = option("--runtime-selector");
    if (selector) { out.runtime_id = null; out.runtime_selector = JSON.parse(selector); }
    else { out.runtime_id = option("--runtime-id"); delete out.runtime_selector; }
    fs.writeFileSync(process.env.FAKE_STATE, JSON.stringify(state));
  }
}
console.log(JSON.stringify(out));
`;

function setup(t) {
  const dir = mkdtempSync(join(tmpdir(), "selector-migration-"));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  const files = Object.fromEntries(["cli.cjs", "state.json", "targets.json", "snapshot.json"].map((f) => [f.split(".")[0], join(dir, f)]));
  writeFileSync(files.cli, fakeCli, { mode: 0o755 });
  const agent = (agentId, name, runtimeId) => ({ id: agentId, name, workspace_id: "ws", runtime_id: runtimeId, archived_at: null });
  const runtime = (rtId, name, capabilities) => ({
    id: rtId, name, workspace_id: "ws", provider: "codex", capabilities, status: "online", visibility: "public", profile_id: null,
  });
  const write = (name, value) => writeFileSync(files[name], JSON.stringify(value));
  const state = () => JSON.parse(readFileSync(files.state, "utf8"));
  write("state", {
    agents: [agent(ALPHA, "alpha", VM1), agent(BETA, "beta", VM2)],
    runtimes: [runtime(MAC, "mac", ["darwin"]), runtime(VM1, "vm1", ["linux"]), runtime(VM2, "vm2", ["linux"])],
    writes: [],
  });
  write("targets", [{ agent_id: ALPHA, requires: [" Linux "] }, { agent_id: BETA, requires: ["linux"] }]);
  const run = (...args) =>
    spawnSync(process.execPath, [script, ...args, "--cli", files.cli], {
      encoding: "utf8", env: { ...process.env, FAKE_STATE: files.state },
    });
  return { files, run, state, write, change: (edit) => { const s = state(); edit(s); write("state", s); } };
}

const bindings = (state) => state.agents.map((a) => [a.runtime_id, a.runtime_selector]);

test("migrate is a dry run unless --apply is given", (t) => {
  const { files, run, state } = setup(t);
  const result = run("migrate", "--targets", files.targets, "--snapshot", files.snapshot);
  assert.equal(result.status, 0, result.stderr);
  assert.match(result.stdout, /Dry run: 2 agent\(s\) would move/);
  assert.deepEqual(state().writes, []);
  assert.equal(existsSync(files.snapshot), false);
});

test("rollback restores every original runtime_id and can be repeated", (t) => {
  const { files, run, state } = setup(t);
  const before = bindings(state());
  const applied = run("migrate", "--targets", files.targets, "--snapshot", files.snapshot, "--apply");
  assert.equal(applied.status, 0, applied.stderr);
  const selector = { provider: "codex", requires: ["linux"], priority_order: [] };
  assert.deepEqual(bindings(state()), [[null, selector], [null, selector]]);

  assert.equal(run("rollback", "--snapshot", files.snapshot).status, 0);
  assert.equal(state().writes.length, 2, "a rollback without --apply must not write");

  const restored = run("rollback", "--snapshot", files.snapshot, "--apply");
  assert.equal(restored.status, 0, restored.stderr);
  assert.deepEqual(bindings(state()), before);

  assert.equal(run("rollback", "--snapshot", files.snapshot, "--apply").status, 0);
  assert.equal(state().writes.length, 4, "restored agents must be skipped");
});

test("a migration that fails halfway can be rolled back", (t) => {
  const { files, run, state, change } = setup(t);
  const before = bindings(state());
  change((s) => { s.failUpdatesFor = BETA; });
  assert.equal(run("migrate", "--targets", files.targets, "--snapshot", files.snapshot, "--apply").status, 1);
  change((s) => { delete s.failUpdatesFor; });
  assert.equal(run("rollback", "--snapshot", files.snapshot, "--apply").status, 0);
  assert.deepEqual(bindings(state()), before);
});

test("one refused target stops the whole migration", (t) => {
  for (const [reason, edit, targets] of [
    [/already uses runtime_selector/, (s) => { s.agents[1].runtime_id = null; s.agents[1].runtime_selector = { provider: "codex" }; }],
    [/not pinned/, (s) => { s.agents[1].runtime_id = null; }],
    [/archived/, (s) => { s.agents[1].archived_at = "2026-01-01T00:00:00Z"; }],
    [/excludes the runtime the agent uses now/, () => {}, [{ agent_id: ALPHA, requires: ["linux"] }, { agent_id: BETA, requires: ["darwin"] }]],
    [/no runtime besides the current one/, (s) => { s.agents[1].runtime_id = MAC; }, [{ agent_id: BETA, requires: ["darwin"] }]],
  ]) {
    const { files, run, state, write, change } = setup(t);
    change(edit);
    if (targets) write("targets", targets);
    const result = run("migrate", "--targets", files.targets, "--snapshot", files.snapshot, "--apply");
    assert.equal(result.status, 1);
    assert.match(result.stderr, reason);
    assert.deepEqual(state().writes, []);
    assert.equal(existsSync(files.snapshot), false);
  }
});

test("rollback leaves an agent alone when its binding changed since", (t) => {
  const { files, run, state, change } = setup(t);
  run("migrate", "--targets", files.targets, "--snapshot", files.snapshot, "--apply");
  change((s) => { s.agents[0].runtime_selector.requires = ["darwin"]; });
  const result = run("rollback", "--snapshot", files.snapshot, "--apply");
  assert.equal(result.status, 1);
  assert.match(result.stderr, /alpha .*binding changed/);
  assert.deepEqual(state().agents[0].runtime_selector.requires, ["darwin"]);
  assert.equal(state().agents[1].runtime_id, VM2);
});

test("an existing snapshot is never overwritten", (t) => {
  const { files, run, state } = setup(t);
  writeFileSync(files.snapshot, "keep");
  assert.equal(run("migrate", "--targets", files.targets, "--snapshot", files.snapshot, "--apply").status, 1);
  assert.equal(readFileSync(files.snapshot, "utf8"), "keep");
  assert.deepEqual(state().writes, []);
});

test("bad usage exits 2", (t) => {
  const { files, run, write } = setup(t);
  assert.equal(run("migrate", "--targets", files.targets, "--apply").status, 2);
  assert.equal(run("rollback").status, 2);
  assert.equal(run("nope").status, 2);
  write("targets", [{ agent_id: "MUL-1" }]);
  assert.equal(run("migrate", "--targets", files.targets).status, 2);
});
