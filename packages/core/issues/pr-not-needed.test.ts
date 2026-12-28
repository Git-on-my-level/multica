// @vitest-environment node
import { expect, it } from "vitest";
import { prNotNeededDetails } from "./pr-not-needed";

it("keeps readable PR references when activity details are incomplete", () => {
  expect(prNotNeededDetails({
    pull_requests: ["github #12", null, {}, "  ", "gitlab #34"],
    pr_not_needed_reason: 42,
  })).toEqual({ prs: "github #12, gitlab #34", reason: "?" });
  expect(prNotNeededDetails(undefined)).toEqual({ prs: "?", reason: "?" });
});
