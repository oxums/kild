// A coding task's conversation as its page shows it (docs/18 "The coding
// chat"): turns of what was asked, the work for it and the answer, made of the
// events the server keeps. Tested in turns.test.ts.
import { codingVerbs, toolLabel, type ToolUI } from "@/assistant/logic";
import { duration } from "@/lib/format";
import { lineDiff } from "@/screens/diff";
import type { AccessAsk, CodingTask, CodingTaskView, LoopEvent } from "./api";

/** One tool call of the agent. */
export interface Step extends ToolUI {
  /** Until it had its result, in ms. */
  tookMs?: number;
}

/** access: hosts that the sandbox asked for, with one id for all of them (Question). */
export type Block = { kind: "text"; text: string } | { kind: "access"; group: string; hosts: string } | { kind: "error" | "note"; text: string; code?: string } | { kind: "steps"; steps: Step[] };

/** The code of the error that kept a pull request from opening (core/coding CodeNotOpened). The agent was not asked, so it says nothing about its answer. */
export const NOT_OPENED = "pull_request";

export interface Turn {
  ask: string;
  /** Sent, and not yet in what the server keeps. */
  sending?: boolean;
  /** Everything up to the last step: tools, the hosts it asked for, and what the agent said between them. */
  work: Block[];
  /** What comes after it: the answer, and how it ended when that is not with an answer. */
  rest: Block[];
  end: "answered" | "stopped" | "failed";
  /** The answer came to its own end. */
  whole: boolean;
  /** It ended somehow. If not, the agent read on the way what comes next, and goes on there. */
  over: boolean;
  /** When it began, and how long it went on. */
  from: number;
  tookMs: number;
}

const time = (at: string | undefined) => Date.parse(at ?? "") || 0;

/** Events as blocks: tool calls in a row are the steps of one block, each with its result. */
export function blocksOf(events: LoopEvent[]): Block[] {
  const out: Block[] = [];
  const byId = new Map<string, Step & { at: number }>();
  const add = (s: Step & { at: number }) => {
    byId.set(s.id, s);
    const last = out[out.length - 1];
    if (last?.kind === "steps") last.steps.push(s);
    else out.push({ kind: "steps", steps: [s] });
  };
  for (const e of events) {
    if (e.type === "tool_call") add({ id: e.toolId ?? String(byId.size), name: e.tool ?? "tool", input: e.input, pending: true, at: time(e.at) });
    else if (e.type === "tool_result") {
      const s = byId.get(e.toolId ?? "");
      // Its call may be gone (too old, or missed live): what it said still shows, as a step of its own.
      if (!s) add({ id: e.toolId ?? `result-${byId.size}`, name: e.tool ?? "tool", result: e.result, isError: e.isError, pending: false, at: 0 });
      // fx says that a tool is over before its result comes: the first of the two is its end.
      else Object.assign(s, { result: e.result, isError: e.isError, tookMs: s.pending && s.at ? Math.max(0, time(e.at) - s.at) : s.tookMs, pending: false });
    } else if (e.type === "access" && e.access) out.push({ kind: "access", group: e.access, hosts: e.text ?? "" });
    else if (e.type === "text" && e.text?.trim()) out.push({ kind: "text", text: e.text });
    else if ((e.type === "error" || e.type === "note") && e.text?.trim()) out.push({ kind: e.type, text: e.text, code: e.code });
  }
  return out;
}

function turnOf(ask: string, events: LoopEvent[]): Turn {
  const blocks = blocksOf(events);
  const at = blocks.findLastIndex((b) => b.kind === "steps" || b.kind === "access") + 1;
  const own = events.filter((e) => e.code !== NOT_OPENED);
  const last = own.findLast((e) => e.type === "note" || e.type === "error" || (e.type === "text" && e.text?.trim()));
  const from = time(events[0]?.at);
  const end = last?.type === "error" ? "failed" : last?.type === "note" && last.code === "stopped" ? "stopped" : "answered";
  const said = blocks.slice(at).some((b) => b.kind === "text");
  const done = own.findLast((e) => e.type !== "note")?.type === "turn"; // no tool ran after it
  return {
    ask,
    work: blocks.slice(0, at),
    rest: blocks.slice(at),
    end,
    whole: said && done,
    over: said || done || end !== "answered",
    from,
    tookMs: Math.max(0, time(own[own.length - 1]?.at) - from),
  };
}

// The turns of before are the same objects as long as nothing came to them, so only the one being written is drawn again.
const known = new WeakMap<LoopEvent, { events: LoopEvent[]; turn: Turn }>();

/** The whole conversation. sending: what the user just said, until it is in events. */
export function turnsOf(prompt: string, events: LoopEvent[], sending?: string): Turn[] {
  const parts: { ask: string; events: LoopEvent[] }[] = [{ ask: prompt, events: [] }];
  for (const e of events) {
    if (e.type === "user") parts.push({ ask: e.text ?? "", events: [e] });
    else parts[parts.length - 1]!.events.push(e);
  }
  const turns = parts.map((p) => {
    const first = p.events[0];
    const was = first && known.get(first);
    if (was && was.events.length === p.events.length && was.events[was.events.length - 1] === p.events[p.events.length - 1]) return was.turn;
    const turn = turnOf(p.ask, p.events);
    if (first) known.set(first, { events: p.events, turn });
    return turn;
  });
  return sending === undefined ? turns : [...turns, { ...turnOf(sending, []), sending: true }];
}

/** Where the last answer began: the turns after that were said while the agent worked. */
export function answerFrom(turns: Turn[]): number {
  let i = turns.length - 1;
  while (i > 0 && !turns[i - 1]!.over) i--;
  return i;
}

/** What a task that starts again is asked: the first words, and those that nothing answered, or not to the end. */
export function unanswered(v: CodingTaskView): string[] {
  const [first, ...later] = turnsOf(v.task.prompt, v.events ?? []);
  return [first!.ask, ...later.slice(later.findLastIndex((t) => t.whole) + 1).map((t) => t.ask), ...(v.queue ?? []).map((m) => m.text)];
}

/** The agent's words at the end of a turn. */
export const answerOf = (t: Turn) => t.rest.flatMap((b) => (b.kind === "text" ? [b.text.trim()] : [])).join("\n\n");

export type StepKind = "run" | "read" | "write" | "edit" | "delete" | "list" | "search" | "web" | "agent" | "other";

// While it runs, by tool or "tool:action" (codingVerbs has the words for when it is over).
const running: Record<string, [StepKind, string]> = {
  run: ["run", "Running"],
  shell: ["run", "Running"],
  "shell:interact": ["run", "Going on with"],
  "shell:stop": ["run", "Stopping"],
  read_file: ["read", "Reading"],
  write_file: ["write", "Writing"],
  edit_file: ["edit", "Editing"],
  delete_file: ["delete", "Deleting"],
  list_files: ["list", "Listing"],
  glob_files: ["list", "Listing"],
  grep_files: ["search", "Searching for"],
  web_fetch: ["web", "Reading"],
  subagent: ["agent", "Looking after a subagent"],
  "subagent:message": ["agent", "Asking a subagent:"],
  "subagent:wait": ["agent", "Waiting for a subagent"],
  toolbox: ["other", "Looking for a tool"],
};

export interface StepView {
  kind: StepKind;
  /** "Running" while it does, "Ran" once it did. */
  verb: string;
  /** The command, path or words it is about. */
  arg: string;
  /** Of the file it changed. */
  path?: string;
  diff?: ReturnType<typeof lineDiff>;
  added: number;
  removed: number;
  /** A command's exit code. */
  exit?: number;
  /** What came back, without the exit code. */
  output: string;
}

const text = (v: unknown) => (typeof v === "string" ? v : "");
/** The model chooses the names of tools, so "constructor" is one too. */
const own = <T,>(o: Record<string, T>, k: string): T | undefined => (Object.hasOwn(o, k) ? o[k] : undefined);

/** A step in a few words, with what a reader wants to see of it. */
export function stepView(s: Step): StepView {
  const args = (s.input && typeof s.input === "object" ? s.input : {}) as Record<string, unknown>;
  const act = `${s.name}:${text(args.action)}`;
  const name = own(codingVerbs, act) ? act : s.name;
  const [did, key] = own(codingVerbs, name) ?? [toolLabel(s.name, s.input), ""];
  const [kind, doing] = own(running, name) ?? ["other", did];
  // The checkout is where everything happens, so its name says nothing (shortcut: only the default coding.workdir; others show whole).
  let arg = key === "" ? "" : key === "session_id" ? "the command" : text(args[key]) || (key === "path" ? "." : "");
  if (key === "command") arg = arg.trim().replace(/^cd \/workspace\/?\s*(&&|;)\s*/, "");
  if (key === "path") arg = arg.replace(/^(\/workspace\/|\.\/)(?=.)/, "");
  const v: StepView = { kind, verb: s.pending ? doing : did, arg, added: 0, removed: 0, output: s.result ?? "" };
  if (kind === "run") {
    const m = /^exit (-?\d+)\b[^\n]*\n?/.exec(v.output);
    if (m) {
      v.exit = Number(m[1]);
      v.output = v.output.slice(m[0].length).replace(/^stdout:\n/, "");
    }
  }
  if (kind === "write" || kind === "edit" || kind === "delete") v.path = arg;
  if (kind === "write") v.diff = lineDiff(null, text(args.content).replace(/\n$/, ""));
  if (kind === "edit") v.diff = lineDiff(text(args.old_string ?? args.old_text), text(args.new_string ?? args.new_text));
  for (const l of v.diff ?? []) {
    if (l.type === "added") v.added++;
    if (l.type === "removed") v.removed++;
  }
  return v;
}

const steps = (blocks: Block[]) => blocks.flatMap((b) => (b.kind === "steps" ? b.steps : []));
const count = (n: number, one: string) => `${n} ${one}${n === 1 ? "" : "s"}`;

/** What the steps of a turn came to: "Changed 2 files, ran 3 commands". */
export function workText(work: Block[]): string {
  const changed = new Set<string>();
  const read = new Set<string>();
  let ran = 0;
  let other = 0;
  for (const s of steps(work)) {
    const v = stepView(s);
    if (v.path !== undefined) changed.add(v.path);
    else if (v.kind === "read") read.add(v.arg);
    else if (v.kind === "run") ran++;
    else other++;
  }
  const said = [changed.size && `changed ${count(changed.size, "file")}`, ran && `ran ${count(ran, "command")}`, read.size && `read ${count(read.size, "file")}`].filter((x) => typeof x === "string");
  if (!said.length) said.push(count(other, "step"));
  return said.join(", ").replace(/^./, (c) => c.toUpperCase());
}

/** Whether a turn's work is worth a line of its own to fold into. */
export const foldable = (work: Block[]) => work.reduce((n, b) => n + (b.kind === "steps" ? b.steps.length : 1), 0) > 2;

/** The step that last changed each file. What a command changed has none. */
export function lastEdits(turns: Turn[]): Map<string, string> {
  const out = new Map<string, string>();
  for (const t of turns) for (const s of steps(t.work)) {
    const path = stepView(s).path;
    if (path && !s.isError) out.set(path, s.id);
  }
  return out;
}

/** Whether a message is longer than so many lines of about eighty characters. */
export const isLong = (s: string, lines: number) => s.split("\n").reduce((n, l) => n + Math.max(1, Math.ceil(l.length / 80)), 0) > lines;

/** Text as a quote to answer. */
export const quote = (s: string) =>
  `${s
    .trim()
    .split("\n")
    .slice(0, 12)
    .map((l) => `> ${l}`)
    .join("\n")}\n\n`;

/** A conversation as Markdown, to paste into an issue or a chat. */
export function conversationText(t: CodingTask, events: LoopEvent[]): string {
  const who = t.agent && t.agent !== "kild" ? t.agent : "Agent";
  const step = (s: Step) => {
    const v = stepView(s);
    return `- ${v.verb}${v.arg ? ` \`${v.arg.replaceAll("\n", " ").replaceAll("`", "'")}\`` : ""}${v.exit ? ` (exit ${v.exit})` : ""}`;
  };
  const say = (b: Block) => (b.kind === "steps" ? b.steps.map(step).join("\n") : b.kind === "text" ? b.text.trim() : b.kind === "access" ? `- Asked for \`${b.hosts}\`` : `> ${b.text}`);
  const turns = turnsOf(t.prompt, events).map((x) => [`**You**\n\n${x.ask}`, ...(x.work.length + x.rest.length ? [`**${who}**`] : []), ...[...x.work, ...x.rest].map(say)].join("\n\n"));
  return [`# ${t.title}`, `${t.repository}, branch \`${t.branch}\``, ...turns].join("\n\n") + "\n";
}

/** How long it waited for people to answer. Nobody worked then. */
export const waited = (work: Block[], asks: AccessAsk[] = []) =>
  work.reduce((sum, b) => sum + (b.kind === "access" ? Math.max(0, ...asks.filter((a) => a.group === b.group && a.answeredAt).map((a) => time(a.answeredAt) - time(a.at))) : 0), 0);

export const workedFor = (t: Turn, waitedMs = 0) => `Worked for ${duration(Math.max(1000, t.tookMs - waitedMs))}`;
