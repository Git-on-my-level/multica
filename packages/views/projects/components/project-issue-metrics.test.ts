// @vitest-environment node
import { describe, expect, it } from "vitest";
import { getProjectProgress } from "./project-issue-metrics";

describe("getProjectProgress", () => {
  it("surfaces project-level totals from the project record when progress is absent", () => {
    const progress = getProjectProgress({ issue_count: 9, done_count: 5 });

    expect(progress).toEqual({
      unit: "issues",
      scope: 9,
      completed: 5,
      started: 0,
      unstarted: 4,
      cancelled: 0,
      percent: 55,
    });
  });
});
