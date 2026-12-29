// ?mock=1: the assistant without a server. It answers like ai/fake: asked
// for a database it stages Postgres and is refused apply; anything else is
// echoed. Streams with small delays so the panel's motion can be seen.
// Attachments upload with fake progress and live as object URLs; like the
// server, it refuses types it can't read and files over 10 MB. "restart"
// asks for an approval card (as in production, D158); "run" streams a command.
import { ApiError } from "@/api/api";
import type { AiStatus, AssistantApi, AssistantApproval, Attachment, ConversationView, StreamLine } from "./api";
import { kindOf, mockUrls } from "./attachments";
import { mockMentions } from "./mock-mentions";
import { placed } from "./store";

const sleep = (ms: number, signal?: AbortSignal) =>
  new Promise<void>((res, rej) => {
    const t = setTimeout(res, ms);
    signal?.addEventListener("abort", () => (clearTimeout(t), rej(Object.assign(new Error("aborted"), { name: "AbortError" }))));
  });

export function mockAssistant(): AssistantApi {
  const convs = new Map<string, ConversationView>();
  convs.set("conv_mention", {
    id: "conv_mention",
    title: "Slow checkout",
    createdAt: "2026-12-28T09:12:00Z",
    updatedAt: "2026-12-28T09:13:00Z",
    items: [
      {
        role: "user",
        text: "Did @old-worker or @production: Redis have anything to do with @checkout p95 ?",
        mentions: [
          { kind: "service", id: "res_gone", label: "old-worker", name: "old-worker", gone: true },
          { kind: "service", id: "res_redis", label: "production: Redis", name: "Redis", icon: { kind: "svgl", value: "redis" }, projectId: "prj_example", project: "example", environmentId: "env_prod", environment: "production" },
          { kind: "monitor", id: "mon_checkout", label: "checkout p95", name: "checkout p95", projectId: "prj_example", project: "example" },
        ],
      },
      { role: "assistant", text: "**old-worker** was deleted, so I can't read it any more. Redis and the monitor have been fine since." },
    ],
  });
  let n = 0;
  const now = () => new Date().toISOString();
  const status: AiStatus = {
    assistant: true,
    coding: true,
    provider: "ai/fake",
    providerKind: "fake",
    model: "fake-1",
    models: [{ id: "fake-1", name: "Fake model", contextTokens: 200000, maxOutputTokens: 8192, default: true, effortLevels: [], inputs: ["text", "image", "pdf"] }],
    promptCaching: false,
    monthlyTokenLimit: 0,
    usage: { workspaceId: "ws", month: now().slice(0, 7), inputTokens: 1820, outputTokens: 412, cacheReadTokens: 0, cacheWriteTokens: 0, turns: 6, costMicros: 0, unpricedTokens: 1820 + 412 },
  };
  const files = new Map<string, Attachment>();
  const approvals = new Map<string, AssistantApproval>();
  return {
    approval: async (id) => {
      const a = approvals.get(id);
      if (!a) throw new ApiError(404, "Not found", "No such approval (it may belong to a deleted conversation).");
      return a.state === "pending" && Date.parse(a.expiresAt) <= Date.now() ? { ...a, state: "expired" } : a;
    },
    async decide(id, approve) {
      const a = approvals.get(id);
      if (!a) throw new ApiError(404, "Not found", "No such approval.");
      if (a.state !== "pending") throw new ApiError(409, "Conflict", "This approval was already used: each one runs once. Ask the assistant again to do it again.");
      await sleep(approve ? 900 : 200);
      const next: AssistantApproval = { ...a, state: approve ? "done" : "denied", result: approve ? "Done (HTTP 202)." : undefined, resolvedAt: now() };
      approvals.set(id, next);
      return next;
    },
    async upload(file, onProgress, signal) {
      if (/\.(exe|dll|bin|zip|dmg|iso)$/i.test(file.name))
        throw new ApiError(422, "Not valid", `${file.name} can't be attached: these files are not in assistant.attachments.types. Attach an image, a PDF, a Word document (.docx) or a text file.`);
      if (file.size > 10 << 20) throw new ApiError(413, "File too large", `${file.name} is over the 10 MB limit (assistant.attachments.max_bytes): attach a smaller file or a part of it.`);
      for (let i = 1; i <= 8; i++) {
        await sleep(70, signal);
        onProgress(i / 8);
      }
      const kind = kindOf(file.name);
      const text = kind === "text" ? await file.text() : "";
      const att: Attachment = {
        id: `att_mock${++n}`,
        name: file.name,
        kind,
        mediaType: kind === "text" ? "text/plain; charset=utf-8" : file.type || "application/octet-stream",
        size: file.size,
        createdAt: now(),
        ...(kind === "text" ? { lines: text.split("\n").length, chars: text.length, inline: text.length <= 20000 } : {}),
      };
      files.set(att.id, att);
      mockUrls.set(att.id, URL.createObjectURL(file));
      return att;
    },
    removeAttachment: async (id) => {
      files.delete(id);
      const url = mockUrls.get(id);
      if (url) URL.revokeObjectURL(url);
      mockUrls.delete(id);
    },
    mentions: mockMentions,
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
      const atts = (body.attachments ?? []).map((id) => files.get(id)).filter((a): a is Attachment => !!a);
      const title = prev?.title ?? (body.text.slice(0, 60) || "Attached files");
      onLine({ type: "started", conversation: { id, title } });
      const at = now();
      const db = /database|postgres/i.test(body.text);
      const appr: AssistantApproval = {
        id: `appr_mock${++n}`, conversationId: id, toolId: "t1", operation: "restart-resource", input: { id: "res_api" }, title: "Restart api",
        reason: "production is a protected environment.", environmentName: "production", production: true, state: "pending", createdAt: at,
        expiresAt: new Date(Date.now() + 10 * 60_000).toISOString(),
      };
      const words = (t: string) => t.split(/(?<= )/).map((x): StreamLine => ({ type: "text", text: x, at }));
      const script: StreamLine[] = /restart/i.test(body.text)
        ? (approvals.set(appr.id, appr), [
            { type: "tool_call", toolId: "t1", tool: "restart-resource", input: { id: "res_api" }, at },
            { type: "tool_result", toolId: "t1", tool: "restart-resource", result: JSON.stringify({ status: "awaiting_approval", approvalId: appr.id, expiresAt: appr.expiresAt, reason: appr.reason }), at },
            ...words("production is protected, so restarting **api** needs your approval: approve the card above when you're ready."),
          ])
        : /\brun\b/i.test(body.text)
        ? [
            { type: "tool_call", toolId: "t1", tool: "exec-resource", input: { id: "res_api", command: "df -h" }, at },
            ...["Filesystem      Size  Used Avail Use% Mounted on\n", "overlay          59G   21G   36G  37% /\n", "tmpfs            64M     0   64M   0% /dev\n"].map(
              (text): StreamLine => ({ type: "tool_output", toolId: "t1", tool: "exec-resource", text, at }),
            ),
            { type: "tool_result", toolId: "t1", tool: "exec-resource", result: '{"exitCode":0,"stdout":"overlay 59G 21G 36G 37% /"}', at },
            ...words("The root filesystem is 37% full: 36 GB free."),
          ]
        : db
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
        : /deployment fail/i.test(body.text) && atts.length
        ? words("The program was built for **x86-64-v3**, and the attached `lscpu` output shows an x86-64-v2 processor without AVX2. It stops at its first AVX2 instruction, which is exit code 132. Use a tag built for older processors, or give the virtual machine the real processor.")
        : "Hello! You said: "
            .concat(body.text, atts.length ? ` (and attached ${atts.map((a) => a.name).join(", ")})` : "")
            .split(/(?<= )/)
            .map((t): StreamLine => ({ type: "text", text: t, at }));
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
        items: [...(prev?.items ?? []), { role: "user", text: body.text, attachments: atts, mentions: body.mentions?.map(placed) }, { role: "assistant", text, tools }],
      };
      convs.set(id, conv);
      onLine({ type: "done", conversation: conv });
    },
  };
}
