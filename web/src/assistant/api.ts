// The assistant's REST seam (core/api/ops_ai.go, D106): model status,
// conversations, and a message streamed as NDJSON events. ?mock=1 uses
// ./mock.ts, loaded on first use.
import { toApiError } from "@/api/http";
import * as sdk from "@/gen/api/sdk.gen";
import type { AiStatus, AssistantSend, ConversationItem, ConversationTool, ConversationView, LoopEvent } from "@/gen/api/types.gen";
import { arr, backendOf, o } from "@/traces/http";

export type { AiStatus, AssistantSend, ConversationItem, ConversationTool, ConversationView, LoopEvent };

/** One line of the stream: a model event, the conversation it belongs to, or the final conversation. */
export type StreamLine = LoopEvent | { type: "started"; conversation: { id: string; title: string } } | { type: "done"; conversation: ConversationView };

export interface AssistantApi {
  status(where: { environmentId?: string; projectId?: string }): Promise<AiStatus>;
  list(): Promise<ConversationView[]>;
  get(id: string): Promise<ConversationView>;
  update(id: string, patch: { title?: string; pinned?: boolean }): Promise<ConversationView>;
  remove(id: string): Promise<void>;
  /** Streams one exchange; resolves when it ended. Abort the signal to stop the model (what it said so far is kept). */
  send(body: AssistantSend, onLine: (l: StreamLine) => void, signal?: AbortSignal): Promise<void>;
}

/** Splits an NDJSON buffer into lines; `rest` is an unfinished last line. */
export function ndjsonLines(buf: string): { lines: StreamLine[]; rest: string } {
  const parts = buf.split("\n");
  const rest = parts.pop() ?? "";
  return { lines: parts.filter((p) => p.trim()).map((p) => JSON.parse(p) as StreamLine), rest };
}

const live: AssistantApi = {
  status: async (q) => (await sdk.getAiStatus({ ...o, query: q })).data,
  list: async () => arr((await sdk.listAssistantConversations({ ...o })).data.items),
  get: async (id) => (await sdk.getAssistantConversation({ ...o, path: { id } })).data,
  update: async (id, body) => (await sdk.updateAssistantConversation({ ...o, path: { id }, body })).data,
  remove: async (id) => void (await sdk.deleteAssistantConversation({ ...o, path: { id } })),
  async send(body, onLine, signal) {
    let res: Response;
    try {
      res = await fetch("/v1/assistant/messages/stream", {
        method: "POST",
        credentials: "include",
        headers: { "Content-Type": "application/json", Accept: "application/x-ndjson, application/problem+json" },
        body: JSON.stringify(body),
        signal,
      });
    } catch (e) {
      if ((e as Error).name === "AbortError") return;
      throw toApiError(e, undefined);
    }
    if (!res.ok || !res.body) {
      const text = await res.text();
      let data: unknown = text;
      try {
        data = JSON.parse(text);
      } catch {
        // the text is the problem
      }
      throw toApiError(data, res);
    }
    const reader = res.body.pipeThrough(new TextDecoderStream()).getReader();
    let buf = "";
    try {
      for (;;) {
        const { value, done } = await reader.read();
        if (done) break;
        const r = ndjsonLines(buf + value);
        buf = r.rest;
        r.lines.forEach(onLine);
      }
    } catch (e) {
      if ((e as Error).name === "AbortError") return;
      throw e;
    }
  },
};

const b = backendOf<AssistantApi>(live, () => import("./mock").then((m) => m.mockAssistant()));
/** Use this, never `live` or the mock directly. */
export const assistantApi = b.api;
/** Tests: replace the backend. */
export const setAssistantApi = b.setOverride;
