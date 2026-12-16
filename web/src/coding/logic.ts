// Pure parts of the coding view: what a state means and what can be done.
import type { ToolUI } from "@/assistant/logic";
import type { CodingTask, LoopEvent, TaskState } from "./api";

export const stateLabel: Record<TaskState, string> = {
  queued: "Queued",
  booting: "Starting sandbox",
  cloning: "Checking out",
  working: "Working",
  idle: "Waiting for you",
  proposing: "Opening pull request",
  done: "Pull request open",
  failed: "Failed",
  cancelled: "Cancelled",
};

export type Tone = "live" | "building" | "queued" | "crashed" | "old" | "staged";

export function stateTone(s: TaskState): Tone {
  switch (s) {
    case "done":
      return "live";
    case "failed":
      return "crashed";
    case "cancelled":
      return "old";
    case "idle":
      return "staged";
    case "queued":
      return "queued";
  }
  return "building";
}

export const terminal = (s: TaskState) => s === "done" || s === "failed" || s === "cancelled";
/** Booting a sandbox (loading.dev trace), versus the agent building (classic). */
export const booting = (s: TaskState) => s === "booting" || s === "cloning";
export const busy = (s: TaskState) => s === "booting" || s === "cloning" || s === "working" || s === "proposing" || s === "queued";

/** Why an action is unavailable (a reason string) or false when it can run. */
export function can(t: CodingTask): Record<"cancel" | "message" | "propose", string | false> {
  return {
    cancel: terminal(t.state) ? "It already ended" : false,
    message: t.headless ? "Headless tasks take no messages" : t.state !== "idle" ? "Wait until it is waiting for you" : false,
    propose: t.headless ? "Headless tasks open their pull request themselves" : t.state !== "idle" ? "Wait until it is waiting for you" : !t.changed?.length ? "It changed no files yet" : false,
  };
}

/** Folds a live event into a transcript (consecutive text joins, like the server stores it). */
export function appendEvent(list: LoopEvent[], e: LoopEvent, max: number): LoopEvent[] {
  const last = list[list.length - 1];
  const next = e.type === "text" && last?.type === "text" ? [...list.slice(0, -1), { ...last, text: (last.text ?? "") + (e.text ?? "") }] : [...list, e];
  return next.length > max ? next.slice(next.length - max) : next;
}

/** owner/name from what people paste: URLs, git@ remotes, .git suffixes. */
export function repoOf(input: string): string {
  let s = input.trim().replace(/\.git$/, "").replace(/\/+$/, "");
  const ssh = /^[\w.-]+@[\w.-]+:(.+)$/.exec(s);
  if (ssh) s = ssh[1] ?? "";
  else s = s.replace(/^[a-z]+:\/\/[^/]+\//i, "");
  const parts = s.split("/").filter(Boolean);
  return parts.length >= 2 ? `${parts[parts.length - 2]}/${parts[parts.length - 1]}` : s;
}

export type Block =
  | { kind: "user" | "text" | "error"; text: string }
  | { kind: "tools"; tools: ToolUI[] };

/** The transcript as blocks: consecutive tool calls form one row of chips, each with its result. */
export function blocksOf(events: LoopEvent[]): Block[] {
  const out: Block[] = [];
  const byId = new Map<string, ToolUI>();
  for (const e of events) {
    if (e.type === "tool_call") {
      const t: ToolUI = { id: e.toolId ?? String(byId.size), name: e.tool ?? "tool", input: e.input, pending: true };
      byId.set(t.id, t);
      const last = out[out.length - 1];
      if (last?.kind === "tools") last.tools.push(t);
      else out.push({ kind: "tools", tools: [t] });
    } else if (e.type === "tool_result") {
      const t = byId.get(e.toolId ?? "");
      if (t) Object.assign(t, { result: e.result, isError: e.isError, pending: false });
    } else if ((e.type === "text" || e.type === "user" || e.type === "error") && e.text?.trim()) {
      out.push({ kind: e.type, text: e.text });
    }
  }
  return out;
}
