// @vitest-environment node
import { describe, expect, it } from "vitest";
import type { TaskMessageEventPayload, TaskMessagePayload } from "../types/events";
import { taskMessagePayloads } from "./task-message-payloads";

const row = (seq: number): TaskMessagePayload => ({
  task_id: "task-1", issue_id: "issue-1", seq, type: "text", content: `row ${seq}`,
});

describe("taskMessagePayloads", () => {
  it("returns a single message as it is and a batch in its own order", () => {
    expect(taskMessagePayloads(row(1))).toEqual([row(1)]);
    expect(taskMessagePayloads({ task_id: "task-1", messages: [row(1), row(2)] })).toEqual([row(1), row(2)]);
  });

  it.each([
    [{ task_id: "task-1", messages: null }, []],
    [{ task_id: "task-1", messages: "x" }, []],
    [{ task_id: "task-1", messages: [null, {}, row(2)] }, [row(2)]],
  ])("drops what it cannot merge from a malformed batch %#", (payload, want) => {
    expect(taskMessagePayloads(payload as unknown as TaskMessageEventPayload)).toEqual(want);
  });
});
