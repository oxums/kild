// The pure parts of the workflows page: its address, what a run and a step say,
// and the time axis of a run.
import { duration } from "@/lib/format";
import type { BulkAction, RunAction, RunStatus, Workflow, WorkflowCounts, WorkflowError, WorkflowLimit, WorkflowRate, WorkflowRun, WorkflowRunView, WorkflowStep, WorkflowHook, WorkflowWebhookCall } from "./types";
import type { RunQuery } from "./api";

// ---------------------------------------------------------------- address

/** hold: paused or stopped, so somebody has to decide. */
export type RunTab = "active" | "hold" | "failed" | "done";

export interface FlowSearch {
  /** Absent: the workflows, unless something below is about runs. */
  view?: "runs";
  env?: string;
  service?: string;
  workflow?: string;
  deployment?: string;
  /** Only runs that the limits count under this value. */
  per?: string;
  status?: RunTab;
  q?: string;
  /** The opened run. */
  run?: string;
  /** Who waits for whom: service/workflow. */
  line?: string;
  /** The webhook of a workflow: service/workflow. */
  hook?: string;
  /** Asks what to start. */
  start?: true;
}

const str = (v: unknown) => (typeof v === "string" && v ? v : typeof v === "number" ? String(v) : undefined);
export const TAB_STATUS: Record<RunTab, RunStatus[]> = { active: ["running", "waiting"], hold: ["paused", "stopped"], failed: ["failed"], done: ["done"] };
/** What the API takes as q. */
export const MAX_QUERY = 200;

export const parseSearch = (s: Record<string, unknown>): FlowSearch => ({
  view: s.view === "runs" ? "runs" : undefined,
  env: str(s.env),
  service: str(s.service),
  workflow: str(s.workflow),
  deployment: str(s.deployment),
  per: str(s.per),
  status: typeof s.status === "string" && Object.hasOwn(TAB_STATUS, s.status) ? (s.status as RunTab) : undefined,
  q: str(s.q)?.slice(0, MAX_QUERY),
  run: str(s.run),
  line: str(s.line),
  hook: str(s.hook),
  start: s.start === true || s.start === "true" ? true : undefined,
});

export const showsRuns = (s: FlowSearch) => s.view === "runs" || !!(s.workflow || s.deployment || s.per || s.status || s.q);
export const queryOf = (s: FlowSearch): RunQuery => ({ environment: s.env, service: s.service, deployment: s.deployment, workflow: s.workflow, per: s.per, status: s.status && TAB_STATUS[s.status], q: s.q });

// ---------------------------------------------------------------- words

export const STATUS_LABEL: Record<RunStatus, string> = { running: "Running", waiting: "Waiting", paused: "Paused", stopped: "Stopped", done: "Done", failed: "Failed", cancelled: "Cancelled" };
/** Its steps are being undone: it is over when that is done. */
export const isUndoing = (r: Pick<WorkflowRun, "undo">) => r.undo === "running" || r.undo === "asking";
/** The state in a word. */
export const stateOf = (r: Pick<WorkflowRun, "status" | "undo">) => ((r.status === "running" || r.status === "waiting") && isUndoing(r) ? "Undoing" : STATUS_LABEL[r.status]);
const UNDONE = { asking: "", running: "", done: "Undone", partly: "Not all undone" };
/** What became of undoing it, once it is over. */
export const undoneText = (r: Pick<WorkflowRun, "status" | "undo">) => (r.status === "paused" && isUndoing(r) ? "Not undone yet" : r.undo ? UNDONE[r.undo] : "");
/** The step that takes back "charge" is named "charge#undo". */
export const stepName = (name: string) => (name.endsWith("#undo") ? `Undo ${name.slice(0, -5)}` : name);
/** What is done, or may be, and can still be taken back: the last one first, as it happens. */
export const undoable = (r: Pick<WorkflowRunView, "timeline">) => {
  const over = new Set(r.timeline.filter((s) => s.undoes && s.state === "done").map((s) => s.undoes));
  return r.timeline.filter((s) => s.undo && (s.state === "done" || s.state === "failed" || s.startedAt || s.busy || s.lost) && !over.has(s.position)).map((s) => s.name).reverse();
};
/** The step a run is at. While it is being undone that is said already. */
export const atStep = (r: Pick<WorkflowRun, "now" | "undo">) => (isUndoing(r) ? r.now?.replace(/#undo$/, "") : r.now);
export const isOver = (r: Pick<WorkflowRun, "status">) => r.status === "done" || r.status === "failed" || r.status === "cancelled";

const nf = new Intl.NumberFormat("en-US");
export const runs = (n: number) => `${nf.format(n)} ${n === 1 ? "run" : "runs"}`;

const DAY = 86_400_000;
/** How long something took: 85 ms, 1.2 s, 2m 05s, 3d 4h. */
export function span(ms: number): string {
  if (ms < 1000) return `${Math.max(0, Math.round(ms))} ms`;
  // 59.96 s would round to 60.0.
  if (ms < 59_950) return `${(ms / 1000).toFixed(1)} s`;
  if (ms < DAY) return duration(ms);
  const h = Math.round(ms / 3_600_000);
  return `${Math.floor(h / 24)}d ${h % 24}h`;
}
/** The same in as few letters as possible, for a narrow place: 40s, 12m, 5h, 3d. */
export const brief = (ms: number) => {
  const [n, unit] = ms < 100_000 ? [1000, "s"] : ms < 100 * 60_000 ? [60_000, "m"] : ms < 2 * DAY ? [3_600_000, "h"] : ([DAY, "d"] as const);
  return `${Math.round(ms / Number(n))}${unit}`;
};
/** How long until then, for a clock that counts down. */
export const left = (ms: number) => (ms < DAY ? duration(Math.max(0, ms)) : span(ms));

export const oneLine = (s: string, max = 80) => {
  const x = s.replace(/\s+/g, " ").trim();
  return x.length > max ? `${x.slice(0, max - 1)}…` : x;
};
export const errorLine = (e: WorkflowError) => oneLine(!e.name || e.name === "Error" ? e.message : `${e.name}: ${e.message}`, 300);
/** The last part of an id, enough to tell rows apart. */
export const shortId = (id: string) => `…${id.slice(-6)}`;
export const nameOf = (r: Pick<WorkflowRun, "workflow" | "id" | "key">) => `${oneLine(r.workflow, 40)} ${r.key ? oneLine(r.key, 30) : shortId(r.id)}`;

/** Why it is as it is, in one line of a list. The step it is at stands beside it. */
export function says(r: WorkflowRun, now: number): string {
  const due = r.nextAt ? Date.parse(r.nextAt) - now : 0;
  switch (r.status) {
    case "failed":
      return r.error ? errorLine(r.error) : (r.reason ?? "Failed");
    case "paused":
    case "cancelled":
      return `${STATUS_LABEL[r.status]}${r.reason ? ` ${oneLine(r.reason, 200)}` : ""}`;
    case "stopped":
      return oneLine(r.reason || "Stopped", 300);
    case "waiting":
      if (r.queued) return "Waits for its turn";
      if (isUndoing(r)) return "Undoing";
      return due > 0 ? `Goes on in ${left(due)}` : "Waits";
    case "running":
      if (isUndoing(r)) return due > 0 ? `Undoing, next try in ${left(due)}` : r.undo === "asking" ? "Undoing, first asks the app what it had begun" : "Undoing";
      return due > 0 ? `Next try in ${left(due)}` : r.now ? "" : "Starts"; // the spinner and the step say the rest
    default:
      return r.startedAt && r.endedAt ? `Took ${span(Date.parse(r.endedAt) - Date.parse(r.startedAt))}` : "Done";
  }
}

export function startedBy(r: WorkflowRun & { queue?: string }): string {
  if (r.parentId) return "by another run";
  if (r.originId) return "again, from an earlier run";
  if (r.event === "schedule") return "by its schedule";
  if (r.event === "webhook") return "by its webhook";
  if (r.event === "queue") return r.queue ? `by a message of ${r.queue}` : "by a message";
  return r.event === "start" ? "by a request" : `by the event ${oneLine(r.event, 60)}`;
}

/** What the value of a limit is, in a word: customer for event.data.customer. */
export const perWord = (per: string | undefined) => (!per ? "" : per === "event.name" ? "event" : oneLine(per.slice(per.lastIndexOf(".") + 1), 30));
/** How the server names runs whose event does not have the value. */
export const NO_KEY = "(none)";
const perText = (per: string | undefined) => (per ? ` per ${perWord(per)}` : "");
const UNITS = [[DAY, "day", "a"], [3_600_000, "hour", "an"], [60_000, "minute", "a"], [1000, "second", "a"]] as const;
export const everyText = (ms: number) => {
  const [n, unit, a] = UNITS.find(([one]) => ms % one === 0) ?? [1, "ms", ""];
  return ms === n ? `${a} ${unit}` : `every ${nf.format(ms / n)} ${unit}${n === 1 ? "" : "s"}`;
};
export const num = (n: number) => nf.format(n);
/** 10 at once per customer. */
export const limitText = (l: WorkflowLimit) => (l.atOnce ? `${num(l.atOnce)} at once${perText(l.per)}${l.total ? `, ${num(l.total)} in all` : ""}` : `${num(l.total ?? 0)} at once in all`);
/** 100 starts an hour per customer. */
export const rateText = (r: WorkflowRate) => `${num(r.starts)} ${r.starts === 1 ? "start" : "starts"} ${everyText(r.everyMs)}${perText(r.per)}`;
/** Runs wait in line, rather than being cancelled at once. */
export const hasLine = (w: Pick<Workflow, "limit" | "rate">) => [w.limit, w.rate].some((l) => l && (l.whenFull ?? "wait") === "wait");

/** How the calls of a webhook are checked, and what somebody has to do at the sender. */
export const HOOK: Record<WorkflowHook["check"], { by: string; how: string }> = {
  github: { by: "Checked by GitHub's signature", how: "At GitHub, in the repository's settings: Webhooks, Add webhook. Paste the address and the secret, and choose application/json." },
  stripe: { by: "Checked by Stripe's signature", how: "At Stripe: Webhooks, Add destination. Paste the address there, and its signing secret here." },
  standard: { by: "Checked by its signature (Standard Webhooks)", how: "Paste the address at the sender, and the signing secret it shows here." },
  secret: { by: "Checked by a secret in a header", how: "Paste the address at the sender. It sends the secret as Authorization: Bearer … or X-Webhook-Secret." },
  open: { by: "Not checked", how: "Paste the address at the sender." },
};
/** Kild can make the secret: of Stripe it is always the sender. */
export const ownSecret = (check: WorkflowHook["check"]) => check !== "stripe" && check !== "open";

/** What became of a call, in a word. */
export const callText = (c: WorkflowWebhookCall) => (c.status === 202 ? "Started a run" : c.status === 200 ? (c.run ? "Came before" : "Nothing to start") : c.status === 503 || c.status === 429 ? "Sent away" : "Refused");

/** What starts a workflow by itself, besides queues and its webhook. */
export const triggers = (w: Workflow) => [...w.events, ...w.schedules.map((s) => `${s.cron}${s.timezone ? ` ${s.timezone}` : ""}`)];

export const sum = (list: readonly Workflow[]): WorkflowCounts =>
  list.reduce((a, { counts: c }) => ({ running: a.running + c.running, waiting: a.waiting + c.waiting, paused: a.paused + c.paused, stopped: a.stopped + c.stopped, failed: a.failed + c.failed }), { running: 0, waiting: 0, paused: 0, stopped: 0, failed: 0 });

// ---------------------------------------------------------------- actions

/** Which runs an action is for, as core/workflows/actions.go (can) has it. */
const FITS: Record<BulkAction, RunStatus[]> = {
  cancel: ["running", "waiting", "paused", "stopped"],
  pause: ["running", "waiting"],
  resume: ["paused", "stopped"],
  retry: ["failed", "stopped"],
  move: ["running", "waiting", "paused", "stopped"],
};
const WHY: Record<BulkAction, string> = {
  cancel: "It is over",
  pause: "It is not running",
  resume: "It is neither paused nor stopped",
  retry: "It has not failed",
  move: "It is over. Run it again instead",
};
/** Why an action is not possible, or false. */
export const noAct = (r: Pick<WorkflowRun, "status" | "undo">, a: RunAction): string | false => (a === "retry" && r.status === "failed" && r.undo ? "Its steps were undone. Run it again instead" : a === "rerun" || FITS[a].includes(r.status) ? false : WHY[a]);
export const fitting = (list: readonly WorkflowRun[], a: BulkAction) => list.filter((r) => !noAct(r, a));
/** The statuses an action is for among those a tab shows. */
export const statusesFor = (a: BulkAction, tab: RunTab | undefined) => FITS[a].filter((s) => (a !== "retry" || s === "failed") && (!tab || TAB_STATUS[tab].includes(s)));

/** What the button of a run does: the one thing that helps now. */
export function mainAction(r: WorkflowRunView): RunAction {
  if (r.status === "failed") return r.undo ? "rerun" : "retry";
  if (r.status === "paused") return "resume";
  // Its version is gone or older than the running one: going on there would stop it again.
  if (r.status === "stopped") return r.current && r.current.id !== r.version?.id ? "move" : "resume";
  return isOver(r) ? "rerun" : "pause";
}

// ---------------------------------------------------------------- time axis

export interface Scale {
  /** Where a time is, from 0 to 1. */
  at(t: number): number;
  /** Idle stretches that are drawn shorter than they were, from 0 to 1. */
  cuts: { from: number; to: number; ms: number }[];
}
export type Span = readonly [from: number, to: number];

/**
 * The time axis of a run. Work keeps its proportions. A stretch in which
 * nothing worked (a sleep of a week, waiting for a person) takes at most
 * `idle` of the width, or the steps around it would be too thin to see.
 */
export function scaleOf(from: number, to: number, work: readonly Span[], idle: number): Scale {
  const end = Math.max(to, from + 1);
  const busy: [number, number][] = [];
  for (const [a, b] of [...work].map(([x, y]) => [Math.max(from, x), Math.min(end, Math.max(x, y))] as const).filter(([x, y]) => y >= x).sort((x, y) => x[0] - y[0])) {
    const last = busy.at(-1);
    if (last && a <= last[1]) last[1] = Math.max(last[1], b);
    else busy.push([a, b]);
  }
  // The axis in pieces, each either work or idle.
  const pieces: { from: number; to: number; idle: boolean; at: number; width: number }[] = [];
  const push = (a: number, b: number, free: boolean) => void (b > a && pieces.push({ from: a, to: b, idle: free, at: 0, width: b - a }));
  let at = from;
  for (const [a, b] of busy) {
    push(at, a, true);
    push(a, b, false);
    at = Math.max(at, b);
  }
  push(at, end, true);

  const gaps = pieces.filter((p) => p.idle).map((p) => p.width);
  const worked = pieces.reduce((n, p) => n + (p.idle ? 0 : p.width), 0);
  // The most a gap may take: its share of a whole that depends on it. Together they leave work at least 40 %.
  const share = Math.min(idle, 0.6 / Math.max(1, gaps.length));
  let cap = Infinity;
  if (worked > 0 && idle < 1) for (let i = 0; i < 40; i++) cap = share * (worked + gaps.reduce((n, g) => n + Math.min(g, cap), 0));
  const cut = (p: (typeof pieces)[number]) => p.idle && p.to - p.from > cap * 1.01;
  let total = 0;
  for (const p of pieces) {
    if (cut(p)) p.width = cap;
    p.at = total;
    total += p.width;
  }
  for (const p of pieces) {
    p.at /= total;
    p.width /= total;
  }
  return {
    at(t) {
      if (t <= from) return 0;
      if (t >= end) return 1;
      let lo = 0;
      let hi = pieces.length - 1;
      while (lo < hi) {
        const mid = (lo + hi + 1) >> 1;
        if (pieces[mid]!.from <= t) lo = mid;
        else hi = mid - 1;
      }
      const p = pieces[lo]!;
      return p.at + (p.width * (t - p.from)) / (p.to - p.from);
    },
    cuts: pieces.filter(cut).map((p) => ({ from: p.at, to: p.at + p.width, ms: p.to - p.from })),
  };
}

/**
 * Shortened stretches are hatched in every row, so a gap is never taken for a short one. All of them are one mask that
 * every row shares: a run may have 500 pauses and 1000 rows, and an element for each would be half a million.
 */
export const cutsMask = (cuts: Scale["cuts"]) => (cuts.length ? `linear-gradient(90deg, ${cuts.map((c) => `#0000 ${pct(c.from)}, #000 ${pct(c.from)} ${pct(c.to)}, #0000 ${pct(c.to)}`).join(", ")})` : "linear-gradient(#0000, #0000)");
const pct = (x: number) => `${+(x * 100).toFixed(3)}%`;

const NICE = [1, 2, 5, 10, 20, 30, 60, 120, 300, 600, 1200, 1800, 3600].map((s) => s * 1000);
/** The next round length, so a bar that grows makes the others smaller only now and then. */
export const roundUp = (ms: number) => NICE.find((n) => n >= ms) ?? Math.ceil(ms / 3_600_000) * 3_600_000;

const time = (iso: string | undefined) => (iso ? Date.parse(iso) : undefined);

/** Failed tries in a row with the same error, which is shown once. */
export function alike(tries: WorkflowStep["tries"]) {
  const out: { from: number; tries: WorkflowStep["tries"] }[] = [];
  for (const [i, t] of tries.entries()) {
    const last = out.at(-1);
    if (last && last.tries[0]!.error.message === t.error.message && last.tries[0]!.error.name === t.error.name) last.tries.push(t);
    else out.push({ from: i, tries: [t] });
  }
  return out;
}

/** When the try that runs now began: due says it, or the end of the one before. */
const tryStart = (s: WorkflowStep, now: number) => {
  const due = time(s.dueAt);
  const last = s.tries.at(-1);
  return due && due <= now && s.tries.length ? due : last ? Date.parse(last.at) + last.ms : (time(s.startedAt) ?? now);
};

/** What of a step was work of the app, for the axis. Sleeping and waiting are not. */
function workOf(s: WorkflowStep, now: number): Span[] {
  if (s.takenOver) return [];
  const out: Span[] = s.tries.map((t) => [Date.parse(t.at), Date.parse(t.at) + t.ms]);
  const [a, b] = [time(s.startedAt), time(s.endedAt)];
  if (s.busy) {
    const from = tryStart(s, now);
    out.push([from, from + roundUp(now - from)]);
  } else if (a && b && (s.kind === "run" || s.kind === "undo" || s.kind === "send" || s.kind === "start")) out.push(s.tries.length ? [b, b] : [a, b]);
  return out;
}

/** The axis for a whole run. */
export function axisOf(r: WorkflowRunView, now: number, idle: number): Scale {
  const from = Date.parse(r.startedAt ?? r.createdAt);
  const work = r.timeline.flatMap((s) => workOf(s, now));
  const ended = time(r.endedAt);
  const dues = isOver(r) ? [] : r.timeline.flatMap((s) => (s.state === "open" && s.dueAt ? [Date.parse(s.dueAt)] : []));
  const last = r.timeline.reduce((n, s) => Math.max(n, time(s.endedAt) ?? 0), 0); // a step may finish after its run
  const to = Math.max(ended ?? now, last, ...dues, ...work.map((w) => w[1]));
  return scaleOf(from, to, work, idle);
}

/** tone: failed: a try that went wrong. rest: between tries. plan: what is still to come. */
export interface Bar {
  from: number;
  to: number;
  tone: "done" | "failed" | "busy" | "idle" | "rest" | "plan" | "queue";
}

/** A step on the axis: waiting for its turn, its tries, and what is still to come. */
export function barsOf(s: WorkflowStep, scale: Scale, now: number, over: boolean): Bar[] {
  const out: Bar[] = [];
  const add = (a: number | undefined, b: number | undefined, tone: Bar["tone"]) => {
    if (a === undefined || b === undefined || b < a) return;
    out.push({ from: scale.at(a), to: scale.at(b), tone });
  };
  const asked = Date.parse(s.askedAt);
  const began = time(s.startedAt);
  const ended = time(s.endedAt);
  const due = time(s.dueAt);
  if (s.takenOver) return [{ from: 0, to: 0, tone: "done" }];
  const sleeps = s.kind === "sleep" || s.kind === "wait" || s.kind === "call";
  if (sleeps) {
    add(asked, ended ?? (over ? asked : now), s.state === "failed" ? "failed" : "idle");
    if (!ended && !over && due && due > now) add(now, due, "plan");
    return out;
  }
  if (began && began > asked) add(asked, began, "queue");
  else if (!began && !over) add(asked, now, "queue");
  const firstTry = s.tries[0] && Date.parse(s.tries[0].at);
  // Between failed tries the step rests. Which part of the end was the last try is not known.
  if (firstTry !== undefined) add(firstTry, ended ?? (over ? undefined : now), "rest");
  for (const t of s.tries) add(Date.parse(t.at), Date.parse(t.at) + t.ms, "failed");
  if (s.busy) add(tryStart(s, now), now, "busy");
  else if ((s.state === "done" || s.late) && ended) add(s.tries.length ? ended : began, ended, "done");
  else if (s.state === "failed" && !s.tries.length) add(began, ended, "failed");
  else if (s.state === "open" && !over && due && due > now) add(now, due, "plan");
  return out;
}

/** What a step says beside its name while it is not done. */
export function stepSays(s: WorkflowStep, now: number, over: boolean): string {
  const due = s.dueAt ? Date.parse(s.dueAt) - now : 0;
  if (s.takenOver) return "Taken over";
  if (s.late) return "Finished after the run";
  if (s.state === "skipped") return s.lost ? "May have run" : "Not needed";
  if (s.state !== "open" || over) return "";
  if (s.busy) return "";
  if (due > 0) return (s.kind === "run" || s.kind === "undo") && s.attempt ? `Next try in ${left(due)}` : left(due);
  if (s.kind === "wait") return "Waits";
  return s.kind === "call" ? "Waits" : "Next";
}

/** The step a run is at, or failed at. */
export const focusStep = (r: WorkflowRunView) =>
  r.error?.step && !isUndoing(r) ? r.timeline.find((s) => s.name === r.error!.step)?.position : isOver(r) ? undefined : r.timeline.findLast((s) => s.state === "open")?.position;
