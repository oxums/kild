// Pure parts of the assistant panel: folding streamed events into the
// conversation, naming tool calls in a few words, and what the panel offers
// next. Tested in logic.test.ts.
import type { PixelKind } from "@/ui/spinners";
import type { Attachment, ConversationView, StreamLine } from "./api";

export interface ToolUI {
  id: string;
  name: string;
  input?: unknown;
  result?: string;
  isError?: boolean;
  /** Still running (no result yet). */
  pending?: boolean;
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
}

/** The server's conversation as panel items. */
export function itemsOf(v: ConversationView | undefined): ItemUI[] {
  return (v?.items ?? []).map((it) => ({
    role: it.role,
    text: it.text,
    tools: (it.tools ?? []).map((t) => ({ ...t, pending: false })),
    model: (it as { model?: string }).model,
    tookMs: (it as { tookMs?: number }).tookMs,
    ...(it.attachments?.length ? { attachments: it.attachments } : {}),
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
  [/^variable-catalog$/, "Read variable references"],
];

// The coding agent's tools (core/coding): verb and the argument to show.
const codingVerbs: Record<string, [string, string]> = {
  run: ["Ran", "command"],
  read_file: ["Read", "path"],
  write_file: ["Wrote", "path"],
  edit_file: ["Edited", "path"],
  list_files: ["Listed", "path"],
  delete_file: ["Deleted", "path"],
};

/** A tool call in a few words: "Staged template postgres", "Listed environments", "Ran npm test". */
export function toolLabel(name: string, input?: unknown): string {
  const args = (input && typeof input === "object" ? input : {}) as Record<string, unknown>;
  const cv = codingVerbs[name];
  if (cv) return `${cv[0]} ${preview(String(args[cv[1]] ?? (cv[1] === "path" ? "." : "")), 60)}`.trim();
  const body = (args.body && typeof args.body === "object" ? args.body : {}) as Record<string, unknown>;
  if (name === "add-dashboard-panel") return `Added panel ${preview(String(body.title ?? ""), 60)}`.trim();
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
  [/^(list|search)[-_]/, "lenticular", "Listing"],
];

/** The spinner and the words for screen readers while a tool call starts. */
export function toolSpinner(name: string | undefined): { kind: PixelKind; label: string } {
  const hit = name ? toolKinds.find(([re]) => re.test(name)) : undefined;
  return hit ? { kind: hit[1], label: hit[2] } : { kind: "stencil", label: "Thinking" };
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

/** Replaces the @mention being typed with `@name `; returns the new text and caret. */
export function insertMention(text: string, start: number, caret: number, name: string): { text: string; caret: number } {
  const ins = `@${name} `;
  return { text: text.slice(0, start) + ins + text.slice(caret), caret: start + ins.length };
}
