import type { TaskMessageEventPayload, TaskMessagePayload } from "../types/events";

/**
 * The messages a `task:message` event carries, in the order the server sent
 * them (`seq` order). A report that persisted one message arrives as that
 * message; one that persisted several arrives as a single batch.
 */
export function taskMessagePayloads(payload: TaskMessageEventPayload): TaskMessagePayload[] {
  if (!("messages" in payload)) return [payload];
  // The frame is unvalidated JSON, and a row without a seq cannot be merged.
  if (!Array.isArray(payload.messages)) return [];
  return payload.messages.filter((message) => typeof message?.seq === "number");
}
