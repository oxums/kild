// Chat operations REST seam (core/api/ops_chat.go, core/chatops, D209). Same
// transport as dns and envs: session cookie, Idempotency-Key on POST, problems
// as ApiError with the server's what / why / fix. Types come from the
// generated client (web/src/gen/api). Mock (?mock=1): src/mock/chat.ts, loaded
// on first use.
import { bootMode } from "@/app/boot";
import { queryClient } from "@/app/queryClient";
import { enc, get, send } from "@/envs/api";
import type { ChatBroken, ChatIdentity, ChatInstance, ChatLinkView, ChatOverview, ChatSubscription } from "@/gen/api/types.gen";

export type { ChatBroken, ChatIdentity, ChatInstance, ChatLinkView, ChatOverview, ChatSubscription };

/** POST /v1/chat/instances/{id}/test. */
export interface ChatTestResult {
  ok: boolean;
  /** What happened, and the fix when it failed. */
  message: string;
  botName?: string;
  teamName?: string;
  messageId?: string;
}

export interface ChatApi {
  overview(): Promise<ChatOverview>;
  test(instance: string, channel?: string): Promise<ChatTestResult>;
  /** all: everyone's (admins). */
  links(all: boolean): Promise<ChatIdentity[]>;
  unlink(id: string): Promise<void>;
  viewLink(token: string): Promise<ChatLinkView>;
  confirmLink(token: string): Promise<ChatIdentity>;
  subscriptions(projectId: string): Promise<ChatSubscription[]>;
  /** Replaces the project's whole list. */
  putSubscriptions(projectId: string, subs: ChatSubscription[]): Promise<ChatSubscription[]>;
}

export const chatKey = {
  all: ["chat"] as const,
  overview: ["chat", "overview"] as const,
  links: (all: boolean) => ["chat", "links", all] as const,
  link: (token: string) => ["chat", "link", token] as const,
  subs: (projectId: string) => ["chat", "subs", projectId] as const,
};

const list = <T>(v: T[] | null | undefined) => v ?? [];

const live: ChatApi = {
  overview: async () => {
    const r = await get<ChatOverview>("/v1/chat");
    return { ...r, instances: list(r.instances), broken: list(r.broken), links: list(r.links) };
  },
  test: (instance, channel) => send<ChatTestResult>("POST", `/v1/chat/instances/${enc(instance)}/test`, channel ? { channel } : {}),
  links: async (all) => list(await get<ChatIdentity[] | null>(`/v1/chat/links${all ? "?all=true" : ""}`)),
  // The id is "instance|chat user id": the bar must be encoded.
  unlink: (id) => send<void>("DELETE", `/v1/chat/links/${enc(id)}`),
  viewLink: (token) => get<ChatLinkView>(`/v1/chat/link?token=${enc(token)}`),
  confirmLink: (token) => send<ChatIdentity>("POST", "/v1/chat/link/confirm", { token }),
  subscriptions: async (projectId) => list(await get<ChatSubscription[] | null>(`/v1/projects/${enc(projectId)}/chat/subscriptions`)),
  putSubscriptions: async (projectId, subscriptions) => list(await send<ChatSubscription[] | null>("PUT", `/v1/projects/${enc(projectId)}/chat/subscriptions`, { subscriptions })),
};

let override: ChatApi | null = null;
let mock: Promise<ChatApi> | null = null;
const backend = (): Promise<ChatApi> =>
  override ? Promise.resolve(override) : bootMode() === "mock" ? (mock ??= import("@/mock/chat").then((m) => m.mockChat())) : Promise.resolve(live);

/** Tests: replace the backend. */
export function setChatApi(a: ChatApi | null) {
  override = a;
}

export const chatApi = new Proxy({} as ChatApi, {
  get: (_, k: keyof ChatApi) =>
    (...args: unknown[]) =>
      backend().then((b) => (b[k] as (...a: unknown[]) => unknown)(...args)),
}) as ChatApi;

/** After a write: every chat view asks again. */
export const refreshChat = () => queryClient.invalidateQueries({ queryKey: chatKey.all });
