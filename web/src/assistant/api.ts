// The assistant's REST seam (core/api/ops_ai.go, D106): model status,
// conversations, and a message streamed as NDJSON events. ?mock=1 uses
// ./mock.ts, loaded on first use.
import { toApiError } from "@/api/http";
import * as sdk from "@/gen/api/sdk.gen";
import type { AiStatus, AssistantApproval, AssistantSend, SearchAssistantMentionsData, Attachment, ConversationItem, ConversationTool, ConversationView, LoopEvent, TokenUsage } from "@/gen/api/types.gen";
import { arr, backendOf, o } from "@/traces/http";
import type { Mention } from "./mentions";

export type { AiStatus, AssistantApproval, AssistantSend, Attachment, ConversationItem, ConversationTool, ConversationView, LoopEvent, TokenUsage };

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
  /** Uploads a file to attach (POST /v1/assistant/attachments), reporting progress 0..1. */
  upload(file: File, onProgress: (p: number) => void, signal?: AbortSignal): Promise<Attachment>;
  /** Deletes an attachment (a chip removed before sending). */
  removeAttachment(id: string): Promise<void>;
  /** What a message can mention (D453): names that hold q, a few of each kind. */
  mentions(q: NonNullable<SearchAssistantMentionsData["query"]>, signal?: AbortSignal): Promise<Mention[]>;
  /** An approval card's state (D157). */
  approval(id: string): Promise<AssistantApproval>;
  /** Approves (runs it once, as you) or declines an approval card. */
  decide(id: string, approve: boolean): Promise<AssistantApproval>;
}

/** POSTs the file with XMLHttpRequest: fetch can't report upload progress. */
function uploadLive(file: File, onProgress: (p: number) => void, signal?: AbortSignal): Promise<Attachment> {
  return new Promise((resolve, reject) => {
    const x = new XMLHttpRequest();
    x.open("POST", `/v1/assistant/attachments?name=${encodeURIComponent(file.name)}`);
    x.withCredentials = true;
    x.responseType = "text";
    x.setRequestHeader("Accept", "application/json, application/problem+json");
    x.setRequestHeader("Idempotency-Key", crypto.randomUUID());
    if (file.type) x.setRequestHeader("Content-Type", file.type);
    x.upload.onprogress = (e) => e.lengthComputable && onProgress(e.loaded / e.total);
    x.onload = () => {
      let data: unknown = x.responseText;
      try {
        data = JSON.parse(x.responseText);
      } catch {
        // the text is the problem
      }
      if (x.status === 201) return resolve(data as Attachment);
      reject(toApiError(data, new Response(null, { status: x.status || 500, statusText: x.statusText })));
    };
    x.onerror = () => reject(toApiError(new Error("network"), undefined));
    x.onabort = () => reject(Object.assign(new Error("aborted"), { name: "AbortError" }));
    signal?.addEventListener("abort", () => x.abort());
    x.send(file);
  });
}

/** Splits an NDJSON buffer into lines; `rest` is an unfinished last line. */
export function ndjsonLines(buf: string): { lines: StreamLine[]; rest: string } {
  const parts = buf.split("\n");
  const rest = parts.pop() ?? "";
  return { lines: parts.filter((p) => p.trim()).map((p) => JSON.parse(p) as StreamLine), rest };
}

/** A stream that closed before its done line. */
export const cutOff =
  "The answer stopped part way: the connection to Kild closed before the model finished (Kild restarted, or a proxy in front of it cut the long request). " +
  "Your message is saved: press Try again. Behind a proxy, raise its read timeout (nginx: proxy_read_timeout 600s; proxy_buffering off).";

const live: AssistantApi = {
  status: async (q) => (await sdk.getAiStatus({ ...o, query: q })).data,
  list: async () => arr((await sdk.listAssistantConversations({ ...o })).data.items),
  get: async (id) => (await sdk.getAssistantConversation({ ...o, path: { id } })).data,
  update: async (id, body) => (await sdk.updateAssistantConversation({ ...o, path: { id }, body })).data,
  remove: async (id) => void (await sdk.deleteAssistantConversation({ ...o, path: { id } })),
  upload: uploadLive,
  removeAttachment: async (id) => void (await sdk.deleteAssistantAttachment({ ...o, path: { id } })),
  mentions: async (query, signal) => arr((await sdk.searchAssistantMentions({ ...o, query, signal })).data.items),
  approval: async (id) => (await sdk.getAssistantApproval({ ...o, path: { id } })).data,
  decide: async (id, approve) => (await (approve ? sdk.approveAssistantAction : sdk.denyAssistantAction)({ ...o, path: { id } })).data,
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
    let ended = false; // done came, or an error the user already sees
    try {
      for (;;) {
        const { value, done } = await reader.read();
        if (done) break;
        const r = ndjsonLines(buf + value);
        buf = r.rest;
        for (const l of r.lines) {
          ended ||= l.type === "done" || l.type === "error";
          onLine(l);
        }
      }
    } catch (e) {
      if ((e as Error).name === "AbortError") return;
      throw e;
    }
    if (!ended && !signal?.aborted) throw new Error(cutOff);
  },
};

const b = backendOf<AssistantApi>(live, () => import("./mock").then((m) => m.mockAssistant()));
/** Use this, never `live` or the mock directly. */
export const assistantApi = b.api;
/** Tests: replace the backend. */
export const setAssistantApi = b.setOverride;
