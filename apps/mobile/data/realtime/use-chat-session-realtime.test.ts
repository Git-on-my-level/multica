// @vitest-environment node
import { QueryClient } from "@tanstack/react-query";
import type { TaskMessagePayload } from "@multica/core/types";
import { expect, it, vi } from "vitest";
import { chatKeys } from "@/data/queries/chat";
import type { WSSubscriptionSetup } from "@/lib/use-ws-subscriptions";
import type { WSClient } from "./ws-client";
import { useChatSessionRealtime } from "./use-chat-session-realtime";

const state = vi.hoisted(() => ({
  qc: undefined as unknown as QueryClient,
  setup: undefined as WSSubscriptionSetup | undefined,
}));
vi.mock("@/data/api", () => ({ api: {} }));
vi.mock("@tanstack/react-query", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@tanstack/react-query")>()),
  useQueryClient: () => state.qc,
}));
vi.mock("@/lib/use-ws-subscriptions", () => ({
  useWSSubscriptions: (setup: WSSubscriptionSetup) => { state.setup = setup; },
}));

it("appends batched and single transcript frames of its own chat only", () => {
  state.qc = new QueryClient();
  useChatSessionRealtime("chat-1");
  const handlers = new Map<string, (payload: unknown) => void>();
  state.setup!({
    on: (event: string, handler: (payload: unknown) => void) => {
      handlers.set(event, handler);
      return () => {};
    },
    onReconnect: () => () => {},
  } as unknown as WSClient, "workspace-1");
  const emit = handlers.get("task:message")!;
  const row = (taskId: string, chatId: string, seq: number): TaskMessagePayload => ({
    task_id: taskId, issue_id: "", chat_session_id: chatId, seq, type: "text", content: `row ${seq}`,
  });
  const batch = (taskId: string, chatId: string, ...seqs: number[]) => ({
    task_id: taskId, chat_session_id: chatId, messages: seqs.map((seq) => row(taskId, chatId, seq)),
  });

  emit(batch("task-1", "chat-1", 1, 2));
  emit(row("task-1", "chat-1", 3));
  emit(batch("task-2", "chat-2", 1, 2));

  const seqs = (taskId: string) =>
    state.qc.getQueryData<TaskMessagePayload[]>(chatKeys.taskMessages(taskId))?.map((m) => m.seq);
  expect(seqs("task-1")).toEqual([1, 2, 3]);
  expect(seqs("task-2")).toBeUndefined();
});
