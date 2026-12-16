// ?mock=1: the assistant without a server. It answers like ai/fake: asked
// for a database it stages Postgres and is refused apply; anything else is
// echoed. Streams with small delays so the panel's motion can be seen.
import type { AiStatus, AssistantApi, ConversationView, StreamLine } from "./api";

const sleep = (ms: number, signal?: AbortSignal) =>
  new Promise<void>((res, rej) => {
    const t = setTimeout(res, ms);
    signal?.addEventListener("abort", () => (clearTimeout(t), rej(Object.assign(new Error("aborted"), { name: "AbortError" }))));
  });

export function mockAssistant(): AssistantApi {
  const convs = new Map<string, ConversationView>();
  let n = 0;
  const now = () => new Date().toISOString();
  const status: AiStatus = {
    assistant: true,
    coding: true,
    provider: "ai/fake",
    providerKind: "fake",
    model: "fake-1",
    models: [{ id: "fake-1", name: "Fake model", contextTokens: 200000, maxOutputTokens: 8192, default: true, effortLevels: [] }],
    promptCaching: false,
    monthlyTokenLimit: 0,
    usage: { workspaceId: "ws", month: now().slice(0, 7), inputTokens: 1820, outputTokens: 412, cacheReadTokens: 0, turns: 6 },
  };
  return {
    status: async () => status,
    list: async () => [...convs.values()].sort((a, b) => Number(!!b.pinned) - Number(!!a.pinned) || b.updatedAt.localeCompare(a.updatedAt)),
    get: async (id) => {
      const c = convs.get(id);
      if (!c) throw new Error("No such conversation (it may have been deleted).");
      return c;
    },
    update: async (id, p) => {
      const c = convs.get(id)!;
      const next = { ...c, ...p, updatedAt: now() };
      convs.set(id, next);
      return next;
    },
    remove: async (id) => void convs.delete(id),
    async send(body, onLine, signal) {
      const id = body.conversationId ?? `conv_mock${++n}`;
      const prev = convs.get(id);
      const title = prev?.title ?? body.text.slice(0, 60);
      onLine({ type: "started", conversation: { id, title } });
      const at = now();
      const db = /database|postgres/i.test(body.text);
      const script: StreamLine[] = db
        ? [
            { type: "tool_call", toolId: "t1", tool: "deploy-template", input: { id: body.environmentId, body: { templateId: "postgres" } }, at },
            { type: "tool_result", toolId: "t1", tool: "deploy-template", result: '{"staged":["Postgres","postgres-data"]}', at },
            { type: "tool_call", toolId: "t2", tool: "apply-changeset", input: { id: body.environmentId, body: { deploy: true } }, at },
            {
              type: "tool_result",
              toolId: "t2",
              tool: "apply-changeset",
              isError: true,
              result: "You cannot call apply-changeset: you may only read and stage changes into the user's draft.",
              at,
            },
            ..."I can't apply changes myself. Postgres is staged in your draft: review it in **Changes** and apply it when you're ready.".split(/(?<= )/).map((t): StreamLine => ({ type: "text", text: t, at })),
          ]
        : "Hello! You said: ".concat(body.text).split(/(?<= )/).map((t): StreamLine => ({ type: "text", text: t, at }));
      const tools: NonNullable<NonNullable<ConversationView["items"]>[number]["tools"]> = [];
      let text = "";
      for (const l of script) {
        await sleep(l.type === "text" ? 40 : 420, signal);
        onLine(l);
        if (l.type === "text") text += l.text ?? "";
        if (l.type === "tool_call") tools.push({ id: l.toolId!, name: l.tool!, input: l.input });
        if (l.type === "tool_result") Object.assign(tools.find((t) => t.id === l.toolId)!, { result: l.result, isError: l.isError });
      }
      const conv: ConversationView = {
        id,
        title,
        createdAt: prev?.createdAt ?? at,
        updatedAt: now(),
        environmentId: body.environmentId,
        items: [...(prev?.items ?? []), { role: "user", text: body.text }, { role: "assistant", text, tools }],
      };
      convs.set(id, conv);
      onLine({ type: "done", conversation: conv });
    },
  };
}
