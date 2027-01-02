// Pure parts of the assistant panel: folding streamed events into the
// conversation, naming tool calls in a few words, and what the panel offers
// next. Tested in logic.test.ts.
import type { PixelKind } from "@/ui/spinners";
import type { Attachment, ConversationView, StreamLine, TokenUsage } from "./api";
import type { Mention } from "./mentions";

export const ASSISTANT_OFF = "The assistant is turned off here. Turn on assistant.enabled in Settings → AI.";

export interface ToolUI {
  id: string;
  name: string;
  input?: unknown;
  result?: string;
  isError?: boolean;
  /** Still running (no result yet). */
  pending?: boolean;
  /** What a running command printed so far (tool_output events, D158). */
  output?: string;
}

export interface ItemUI {
  role: "user" | "assistant";
  text: string;
  tools: ToolUI[];
  /** What went wrong in this exchange, with the server's fix. */
  error?: string;
  /** The model id that served this answer (assistant items, once stored). */
  model?: string;
  /** How long the answer took, tool calls included (assistant items, once stored). */
  tookMs?: number;
  /** The error's stable code, when the panel can offer the fix itself (no_provider). */
  errorCode?: string;
  /** Files sent with a user message. */
  attachments?: Attachment[];
  /** What "@label" in a user message points at. */
  mentions?: Mention[];
  /** Tokens the answer used, cache reads and writes included (assistant items, once stored). */
  usage?: TokenUsage;
}

/** The server's conversation as panel items. */
export function itemsOf(v: ConversationView | undefined): ItemUI[] {
  return (v?.items ?? []).map((it) => ({
    role: it.role,
    text: it.text,
    tools: (it.tools ?? []).map((t) => ({ ...t, pending: false })),
    model: (it as { model?: string }).model,
    tookMs: (it as { tookMs?: number }).tookMs,
    ...(it.usage ? { usage: it.usage } : {}),
    ...(it.attachments?.length ? { attachments: it.attachments } : {}),
    ...(it.mentions?.length ? { mentions: it.mentions } : {}),
  }));
}

function lastAssistant(items: ItemUI[]): [ItemUI[], ItemUI] {
  const last = items[items.length - 1];
  if (last?.role === "assistant") {
    const copy = { ...last, tools: [...last.tools] };
    return [[...items.slice(0, -1), copy], copy];
  }
  const fresh: ItemUI = { role: "assistant", text: "", tools: [] };
  return [[...items, fresh], fresh];
}

/** Folds one streamed line into the items (a new array; the input is never changed). */
export function applyLine(items: ItemUI[], l: StreamLine): ItemUI[] {
  switch (l.type) {
    case "text": {
      const [next, a] = lastAssistant(items);
      a.text += l.text ?? "";
      return next;
    }
    case "tool_call": {
      const [next, a] = lastAssistant(items);
      a.tools.push({ id: l.toolId ?? String(a.tools.length), name: l.tool ?? "tool", input: l.input, pending: true });
      return next;
    }
    case "tool_output": {
      const [next, a] = lastAssistant(items);
      a.tools = a.tools.map((t) => (t.id === l.toolId ? { ...t, output: (t.output ?? "") + (l.text ?? "") } : t));
      return next;
    }
    case "tool_result": {
      const [next, a] = lastAssistant(items);
      a.tools = a.tools.map((t) => (t.id === l.toolId ? { ...t, result: l.result, isError: l.isError, pending: false } : t));
      return next;
    }
    case "error": {
      const [next, a] = lastAssistant(items);
      a.error = l.text;
      a.errorCode = (l as { code?: string }).code;
      a.tools = a.tools.map((t) => (t.pending ? { ...t, pending: false, isError: true, result: t.result ?? "Stopped before it answered." } : t));
      return next;
    }
    case "done": {
      if (!("conversation" in l)) return items; // the model loop's own done event; the server's comes last
      const done = itemsOf(l.conversation);
      // Keep an error the stream reported: the stored conversation has no place for it.
      const { error: err, errorCode } = items[items.length - 1] ?? {};
      const last = done[done.length - 1];
      if (err && last?.role === "assistant") done[done.length - 1] = { ...last, error: err, errorCode };
      // Failed before the model's first reply: the stored conversation ends with the question, so the error gets its own bubble.
      else if (err) done.push({ role: "assistant", text: "", tools: [], error: err, errorCode });
      return done;
    }
  }
  return items;
}

const verbs: [RegExp, string][] = [
  [/^list-port-servers$/, "Looked where the port can open"],
  [/^get-host-memory$/, "Read the machine's memory"],
  [/^get-resource-swap$/, "Looked how much of it is in swap"],
  [/^list-/, "Listed"],
  [/^get-/, "Read"],
  [/^search-/, "Searched"],
  [/^stage-/, "Staged"],
  [/^deploy-template$/, "Staged template"],
  [/^render-template$/, "Previewed template"],
  [/^discard-/, "Discarded"],
  [/^resource-logs$/, "Read logs"],
  [/^query-telemetry$/, "Ran a telemetry query"],
  [/^validate-telemetry-query$/, "Checked a telemetry query"],
  [/^resource-variables$/, "Read variables"],
  [/^restart-resource$/, "Restarted"],
  [/^redeploy-resource$/, "Redeployed"],
  [/^rollback-deployment$/, "Rolled back"],
  [/^wake-resource$/, "Woke"],
  [/^sleep-resource$/, "Put to sleep"],
  [/^explain-error$/, "Explained an error"],
  [/^create-coding-task$/, "Asked to start a coding task"],
  [/^remember$/, "Suggested a note"],
  [/^run-saved-query$/, "Ran a saved query"],
  [/^monitor-history$/, "Read alert history"],
  [/^update-issue$/, "Changed an error"],
  [/^take-volume-snapshot$/, "Took a snapshot"],
  [/^restore-volume-snapshot$/, "Restored a snapshot"],
  [/^test-function$/, "Tested a function"],
  [/^pause-resource$/, "Paused"],
  [/^resume-resource$/, "Resumed"],
  [/^sleep-environment$/, "Put to sleep"],
  [/^wake-environment$/, "Woke an environment"],
  [/^web_search$/, "Searched the web"],
  [/^try-router-rules$/, "Tried router rules"],
  [/^router-rule-hits$/, "Read router rule hits"],
  [/^variable-catalog$/, "Read variable references"],
];

// These wait for a click on their card (core/api assistantManage).
const asks = /^(create|update|delete|ack|silence|unsilence)-(project|environment|dashboard|monitor|saved-query|issue|volume-snapshot)$/;
const askVerbs: Record<string, string> = { update: "change", ack: "acknowledge" };

// The tools of the coding agents, Kild's own (core/coding) and fx: verb and
// the argument to show; "tool:action" where one tool does several things.
export const codingVerbs: Record<string, [string, string]> = {
  run: ["Ran", "command"],
  read_file: ["Read", "path"],
  write_file: ["Wrote", "path"],
  edit_file: ["Edited", "path"],
  list_files: ["Listed", "path"],
  delete_file: ["Deleted", "path"],
  shell: ["Ran", "command"],
  "shell:interact": ["Went on with", "session_id"],
  "shell:stop": ["Stopped", "session_id"],
  glob_files: ["Listed", "pattern"],
  grep_files: ["Searched for", "pattern"],
  web_fetch: ["Read", "url"],
  subagent: ["Looked after a subagent", ""],
  "subagent:message": ["Asked a subagent:", "message"],
  "subagent:wait": ["Waited for a subagent", ""],
  toolbox: ["Looked for a tool", ""],
};

/** Its call became a card that waits for a click. */
export const waits = (result?: string) => !!result?.includes('"status":"awaiting_approval"');

/** A tool call in a few words: "Staged template postgres", "Listed environments", "Ran npm test". */
export function toolLabel(name: string, input?: unknown, asked = false): string {
  if (name === "switch-port-server") return `Asked to switch to ${preview(String(((input ?? {}) as { to?: unknown }).to ?? "another server"), 60)}`;
  if (asked && !asks.test(name) && name !== "create-coding-task") return `Asked to ${name.startsWith("exec-") ? "run a command" : name.replace(/-/g, " ").replace("issue", "error")}`;
  const args = (input && typeof input === "object" ? input : {}) as Record<string, unknown>;
  const cv = codingVerbs[`${name}:${String(args.action)}`] ?? codingVerbs[name];
  if (cv) return `${cv[0]} ${preview(String(args[cv[1]] ?? (cv[1] === "path" ? "." : "")), 60)}`.trim();
  const body = (args.body && typeof args.body === "object" ? args.body : {}) as Record<string, unknown>;
  if (name === "add-dashboard-panel") return `Added panel ${preview(String(body.title ?? ""), 60)}`.trim();
  if (name === "exec-sandbox" || name === "exec-resource") return `Ran ${preview(String(args.command ?? body.command ?? ""), 60)}`.trim();
  if (name === "web_search" && args.query) return `Searched the web for ${preview(String(args.query), 60)}`;
  const ask = name === "update-issue" ? null : asks.exec(name);
  if (ask) return `Asked to ${askVerbs[ask[1]!] ?? ask[1]} ${ask[2] === "issue" ? "error" : ask[2]!.replace("-", " ")}`;
  for (const [re, verb] of verbs) {
    if (!re.test(name)) continue;
    if (name === "deploy-template" || name === "render-template") return `${verb} ${String(body.templateId ?? body.name ?? "")}`.trim();
    if (verb.includes(" ")) return verb;
    const what = name.replace(re, "").replace(/-/g, " ");
    return `${verb} ${what}`.trim();
  }
  return name.replace(/-/g, " ");
}

/** A panel the assistant put on a dashboard (add-dashboard-panel, D156), for the tool row's Undo and Open dashboard. */
export interface PanelAdded {
  projectId: string;
  dashboardId: string;
  dashboardName: string;
  panelId: string;
  title: string;
  created: boolean;
}

/** What add-dashboard-panel added, or null for any other call, a failed one or one still running. */
export function panelAdded(t: ToolUI): PanelAdded | null {
  if (t.name !== "add-dashboard-panel" || t.pending || t.isError || !t.result) return null;
  try {
    const r = JSON.parse(t.result) as { dashboardId?: string; dashboardName?: string; created?: boolean; panel?: { id?: string; title?: string } };
    const projectId = (t.input as { id?: unknown } | undefined)?.id;
    if (typeof projectId !== "string" || !r.dashboardId || !r.panel?.id) return null;
    return { projectId, dashboardId: r.dashboardId, dashboardName: r.dashboardName ?? "", panelId: r.panel.id, title: r.panel.title ?? "", created: !!r.created };
  } catch {
    return null;
  }
}

const staging = new Set(["stage-change", "deploy-template", "discard-change", "discard-changeset"]);

/** Whether the last exchange changed the user's draft: the panel then offers to review it. */
export function changedDraft(items: ItemUI[]): boolean {
  const last = items[items.length - 1];
  return last?.role === "assistant" && last.tools.some((t) => staging.has(t.name) && !t.isError && !t.pending);
}

// What the Thinking spinner turns into for a moment when a tool starts, by
// operation id (assistant.tools; any API operation can be listed there), first
// match wins: logs before lists (search-project-logs), anything else stays stencil.
const toolKinds: [RegExp, PixelKind, string][] = [
  [/(^|[-_])logs?([-_]|$)/, "knot", "Reading logs"],
  [/variable|secret/, "vault", "Reading variables"],
  [/^(stage|discard|propose)-|^deploy-template$/, "beacon", "Staging a change"],
  [/^(create|update|delete|take|restore|pause|resume|sleep|switch|ack|silence|unsilence)-(?!coding)/, "beacon", "Preparing a change"],
  // Before listing, so list-dashboards reads as metrics.
  [/metric|telemetr|dashboard|chart|usage|stats$/, "lockstep", "Reading metrics"],
  [/^(list|search)[-_]/, "lenticular", "Listing"],
];

/** The spinner and the words for screen readers while a tool call starts. */
export function toolSpinner(name: string | undefined): { kind: PixelKind; label: string } {
  const hit = name ? toolKinds.find(([re]) => re.test(name)) : undefined;
  return hit ? { kind: hit[1], label: hit[2] } : { kind: "stencil", label: "Thinking" };
}

/** An action waiting for the user's click (D158): the call's result names the approval. */
export interface PendingApproval {
  approvalId: string;
  expiresAt: string;
  reason: string;
}

/** The approval a tool call asked for, or null (any other result). */
export function approvalOf(t: ToolUI): PendingApproval | null {
  if (t.pending || t.isError || !t.result?.includes("awaiting_approval")) return null;
  try {
    const r = JSON.parse(t.result) as { status?: string; approvalId?: string; expiresAt?: string; reason?: string };
    return r.status === "awaiting_approval" && r.approvalId ? { approvalId: r.approvalId, expiresAt: r.expiresAt ?? "", reason: r.reason ?? "" } : null;
  } catch {
    return null;
  }
}

/** A note the assistant suggested remembering (the remember tool, D159), or null. */
export function noteOf(t: ToolUI): { scope: "project" | "personal"; note: string } | null {
  if (t.name !== "remember" || t.pending || t.isError) return null;
  const i = (t.input ?? {}) as { scope?: unknown; note?: unknown };
  const note = typeof i.note === "string" ? i.note.trim() : "";
  return note && (i.scope === "project" || i.scope === "personal") ? { scope: i.scope, note } : null;
}

/** Notes with one more line; an exact repeat is not added twice. */
export function appendNote(current: string, note: string): string {
  const lines = current.split("\n").map((l) => l.trim()).filter(Boolean);
  if (!lines.some((l) => l.toLowerCase() === note.trim().toLowerCase())) lines.push(note.trim());
  return lines.join("\n");
}

/** A web search's query and sources (the provider's own search tool), or null. */
export function webSearchOf(t: ToolUI): { query: string; sources: { title: string; url: string }[] } | null {
  if (t.name !== "web_search" || t.pending || !t.result) return null;
  try {
    const r = JSON.parse(t.result) as { query?: string; sources?: { title?: string; url?: string }[] };
    const sources = (r.sources ?? []).flatMap((s) => (s.url && /^https?:\/\//.test(s.url) ? [{ title: s.title || s.url, url: s.url }] : []));
    return { query: r.query ?? String((t.input as { query?: unknown } | undefined)?.query ?? ""), sources };
  } catch {
    return null;
  }
}

/** What try-router-rules found, in a few words: "matched CORS preflight: answers 204", or "". */
export function routerTryOf(result: string | undefined): string {
  try {
    const r = JSON.parse(result ?? "") as {
      valid?: boolean;
      errors?: unknown[];
      result?: { outcome?: string; status?: number; location?: string; steps?: { ruleId?: string; name?: string; matched?: boolean; skipped?: boolean }[] };
    };
    if (r.valid === false) return `invalid rules (${r.errors?.length ?? 0} ${r.errors?.length === 1 ? "problem" : "problems"})`;
    const res = r.result;
    if (!res) return "";
    const hit = (res.steps ?? []).filter((x) => x.matched && !x.skipped).map((x) => x.name || x.ruleId || "a rule");
    const outcome =
      res.outcome === "respond" ? `answers ${res.status ?? ""}`.trim()
      : res.outcome === "redirect" ? `redirects to ${res.location ?? ""}`.trim()
      : res.outcome === "block" ? `blocks it${res.status ? ` (${res.status})` : ""}`
      : "goes to the service";
    return hit.length ? `matched ${hit.join(", ")}: ${outcome}` : `no rule matched: ${outcome}`;
  } catch {
    return "";
  }
}

/** The coding task a finished create-coding-task approval started, from its result. */
export function codingTaskOf(result: string | undefined): { id: string; environmentId?: string; title?: string } | null {
  try {
    const r = JSON.parse(result ?? "") as { id?: string; environmentId?: string; title?: string };
    return r.id ? { id: r.id, environmentId: r.environmentId, title: r.title } : null;
  } catch {
    return null;
  }
}

/** "1,204 in · 310 out · 18,400 from cache · 2,100 cached" (the model chip's tooltip), or "". */
export function usageText(u: TokenUsage | undefined): string {
  if (!u) return "";
  const n = (v: number | undefined) => (v ?? 0).toLocaleString("en-US");
  const parts = [`${n(u.inputTokens)} in`, `${n(u.outputTokens)} out`];
  if (u.cacheReadTokens) parts.push(`${n(u.cacheReadTokens)} read from cache`);
  if (u.cacheWriteTokens) parts.push(`${n(u.cacheWriteTokens)} written to cache`);
  return parts.join(" · ");
}

/** The page the user is on, for the assistant's context: the tab's title and the path. */
export function pageOf(title: string, pathname: string): string {
  const t = title.replace(/\s*[·|-]\s*Kild$/, "").trim();
  return preview(t ? `${t} (${pathname})` : pathname, 290);
}

/** Suggestions from ui.assistant.suggestions ("a|b|c"). */
export const suggestionsOf = (setting: string) =>
  setting
    .split("|")
    .map((s) => s.trim())
    .filter(Boolean);

/** The first n characters, on one line. */
export function preview(s: string | undefined, n: number): string {
  const one = (s ?? "").replace(/\s+/g, " ").trim();
  return one.length > n ? one.slice(0, n - 1) + "…" : one;
}

/** Pretty JSON for a tool's input or a JSON result; anything else as is. */
export function pretty(v: unknown): string {
  if (typeof v === "string") {
    try {
      return JSON.stringify(JSON.parse(v), null, 2);
    } catch {
      return v;
    }
  }
  return JSON.stringify(v ?? {}, null, 2);
}

/** The @mention being typed just before the caret ("@" at the start or after a space), or null. */
export function mentionAt(text: string, caret: number): { start: number; query: string } | null {
  const m = /(^|\s)@([^\s@]*)$/.exec(text.slice(0, caret));
  return m ? { start: caret - m[2]!.length - 1, query: m[2]! } : null;
}
