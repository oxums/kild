// The pure parts of the errors page: its address, what a row says, folding a
// stack trace, copying as text, and the way back from a change.
import type { DeploymentState } from "@/api/types";
import type { FixHint } from "@/fixes/logic";
import { ago } from "@/lib/format";
import type { IssueQuery } from "./api";
import type { IssueChange, IssueDeployment, IssueDetail, IssueEvent, IssueException, IssueFrame, IssueStatus, IssueView } from "./types";

// ---------------------------------------------------------------- address

export interface ErrorsSearch {
  /** Absent: open. */
  status?: "resolved" | "ignored";
  /** Absent: every environment. */
  env?: string;
  service?: string;
  deployment?: string;
  /** Absent: last seen. */
  sort?: "count";
  q?: string;
  /** The opened one. */
  issue?: string;
}

const str = (v: unknown) => (typeof v === "string" && v ? v : undefined);
/** What the API takes as ignoreCount. */
export const MAX_COUNT = 1_000_000_000;
/** What the API takes as q. */
export const MAX_QUERY = 200;

export const parseSearch = (s: Record<string, unknown>): ErrorsSearch => ({
  status: s.status === "resolved" || s.status === "ignored" ? s.status : undefined,
  env: str(s.env),
  service: str(s.service),
  deployment: str(s.deployment),
  sort: s.sort === "count" ? "count" : undefined,
  // An all-digit search comes out of the address as a number.
  q: str(typeof s.q === "number" ? String(s.q) : s.q)?.slice(0, MAX_QUERY),
  issue: str(s.issue),
});

export const queryOf = (s: ErrorsSearch): IssueQuery => ({ status: s.status ?? "open", environment: s.env, service: s.service, deployment: s.deployment, sort: s.sort ?? "last", q: s.q });

// ---------------------------------------------------------------- words

const nf = new Intl.NumberFormat("en-US");
const short = new Intl.NumberFormat("en-US", { notation: "compact", maximumFractionDigits: 1 });
export const full = (n: number) => nf.format(n);
/** 1,204 as it is, 128,400 as 128.4K: a count never widens its column. */
export const compact = (n: number) => (n < 10_000 ? nf.format(n) : short.format(n));
export const times = (n: number) => (n === 1 ? "once" : `${full(n)} times`);
export const errors = (n: number) => `${full(n)} ${n === 1 ? "error" : "errors"}`;

export const shaOf = (d: IssueDeployment) => d.commitSha?.slice(0, 7) || d.title || d.id;
export const titleOf = (i: Pick<IssueView, "type" | "message">) => i.type || i.message || "Error without a message";
export const placeOf = (i: Pick<IssueView, "function" | "file" | "line">) => {
  const at = i.file ? `${i.file}${i.line ? `:${i.line}` : ""}` : "";
  return i.function && at ? `${i.function} (${at})` : i.function || at;
};
/** Names one in a toast or question. The app printed it, so no more than a line of it. */
export const nameOf = (i: Pick<IssueView, "type" | "message">) => {
  const s = titleOf(i).replace(/\s+/g, " ").trim();
  return s.length > 60 ? `${s.slice(0, 59)}…` : s;
};

/** "12 minutes": how long something has been so. */
export const since = (iso: string, now: number) => {
  const s = Math.max(0, Math.round((now - Date.parse(iso)) / 1000));
  const say = (n: number, unit: string) => `${n} ${unit}${n === 1 ? "" : "s"}`;
  if (s < 60) return "less than a minute";
  if (s < 3600) return say(Math.round(s / 60), "minute");
  if (s < 86_400) return say(Math.round(s / 3600), "hour");
  return say(Math.round(s / 86_400), "day");
};

/** What is true when a deployment brought no new error. live: it was up once. ok: that is good news. */
export function nothingNew(state: DeploymentState, live: boolean, went: string): { text: string; ok: boolean } {
  if (state === "queued" || state === "waiting" || state === "building") return { text: "Nothing of it runs yet.", ok: false };
  if (state === "deploying") return { text: "It is still starting. No new errors so far.", ok: false };
  if (state === "failed") return { text: live ? "No new errors before it failed." : "It failed before it went live, without a new error.", ok: false };
  if (state === "crashed") return { text: live ? "No new errors before it crashed." : "It crashed while starting, without a new error. Its logs may say why.", ok: false };
  return { text: live ? `No new errors since this went live ${went} ago.` : "No new errors so far.", ok: true };
}

/** The deployment a resolved error still occurs in: an older one that is not gone yet. */
export const stillIn = (i: IssueView): IssueDeployment | undefined => (i.status === "resolved" && i.resolvedAt && Date.parse(i.lastSeen) > Date.parse(i.resolvedAt) ? i.lastIn : undefined);
export const cameBack = (i: IssueView) => i.status === "open" && !!i.returnedAt;

/** What an ignored one waits for. */
export function ignoredFor(i: IssueView, now: number): string {
  if (i.status !== "ignored") return "";
  if (i.ignoreLeft) return i.ignoreLeft === 1 ? "until it happens once more" : `until ${full(i.ignoreLeft)} more`;
  if (i.ignoreUntil) return `for ${since(new Date(now).toISOString(), Date.parse(i.ignoreUntil))} more`;
  return "for ever";
}

/** Why a change is not possible, or false. */
export const noEdit = (list: readonly IssueView[]): string | false => {
  const i = list.find((x) => !x.canEdit);
  return i ? `You may read the errors of ${i.environmentName}, but not change them. That needs the editor role and, if the environment is protected, a grant in its Protection settings. An owner of the project gives both.` : false;
};
/** Why these cannot be one, or false. */
export function noMerge(list: readonly IssueView[]): string | false {
  if (list.length < 2) return "Select two or more of one service";
  if (list.some((i) => i.other)) return "Other errors are many different ones";
  if (list.some((i) => i.serviceId !== list[0]!.serviceId)) return "Only errors of one service can be merged";
  return noEdit(list);
}
/** The one that stays: it happened most, and is the oldest of those. */
export const mergeInto = (list: readonly IssueView[]) => [...list].sort((a, b) => b.count - a.count || Date.parse(a.firstSeen) - Date.parse(b.firstSeen))[0]!;

export const hintOf = (h: NonNullable<IssueDetail["hint"]>): FixHint => ({ ...h, steps: h.steps ?? [] });

// ---------------------------------------------------------------- changes

/** The change that puts back what `i` was before the change `c`. */
export function undoOf(i: IssueView, c: IssueChange): IssueChange {
  const back: IssueChange = {};
  if (c.assignee !== undefined) back.assignee = i.assignee?.id ?? "";
  if (!c.status) return back;
  back.status = i.status;
  // Without the deployment it was resolved in, "running" is the closest there is.
  if (i.status === "resolved" && i.resolvedIn) back.resolvedIn = i.resolvedIn.id;
  if (i.status === "ignored" && i.ignoreUntil) back.ignoreUntil = i.ignoreUntil;
  if (i.status === "ignored" && i.ignoreLeft) back.ignoreCount = i.ignoreLeft;
  return back;
}

/** `i` as it will be, shown until the server answers. */
export function patched(i: IssueView, c: IssueChange, person: IssueView["assignee"], now: number): IssueView {
  const x = { ...i };
  if (c.assignee !== undefined) x.assignee = person;
  if (!c.status) return x;
  x.status = c.status;
  x.resolvedAt = x.resolvedIn = x.ignoreUntil = x.ignoreLeft = undefined;
  if (c.status === "resolved") {
    x.resolvedAt = new Date(now).toISOString();
  }
  if (c.status === "ignored") {
    x.ignoreUntil = c.ignoreUntil;
    x.ignoreLeft = c.ignoreCount || undefined;
  }
  return x;
}

// ---------------------------------------------------------------- list

/**
 * Which rows to show, in order, while people read. At the top the list is what
 * the server says. Further down it keeps its order and holds new ones back
 * (fresh counts them); what the next page brings joins at the end.
 */
export function hold(shown: readonly string[], ids: readonly string[], atTop: boolean): { ids: string[]; fresh: number } {
  const was = new Set(shown);
  if (atTop || !shown.some((id) => ids.includes(id))) return { ids: [...ids], fresh: 0 };
  const now = new Set(ids);
  const last = ids.findLastIndex((id) => was.has(id));
  const added = ids.filter((id, i) => i > last && !was.has(id));
  return { ids: [...shown.filter((id) => now.has(id)), ...added], fresh: ids.length - ids.filter((id) => was.has(id)).length - added.length };
}

// ---------------------------------------------------------------- stack trace

export type FrameRow = { kind: "frame"; frame: IssueFrame; at: number } | { kind: "lib"; frames: IssueFrame[]; at: number; label: string };

/** Where a run of library lines is, when one name says it. */
function whereIs(frames: readonly IssueFrame[]): string {
  const home = (f: IssueFrame) => {
    const s = f.file || f.text;
    if (/node_modules/.test(s)) return "node_modules";
    if (/(site|dist)-packages/.test(s)) return "site-packages";
    if (/\/gems\//.test(s)) return "gems";
    if (/\bvendor\//.test(s)) return "vendor";
    if (/\bnode:|<frozen |\/usr\/(local\/)?(lib|go)\//.test(s)) return "the runtime";
    return "";
  };
  const names = new Set(frames.map(home));
  const [only] = names;
  return names.size === 1 && only ? only : "libraries";
}

/** The app's own lines stand alone; each run of library lines is one row that opens. */
export function foldFrames(frames: readonly IssueFrame[]): FrameRow[] {
  const out: FrameRow[] = [];
  frames.forEach((frame, at) => {
    const last = out.at(-1);
    if (frame.app) out.push({ kind: "frame", frame, at });
    else if (last?.kind === "lib") last.frames.push(frame);
    else out.push({ kind: "lib", frames: [frame], at, label: "" });
  });
  for (const r of out) if (r.kind === "lib") r.label = `${r.frames.length} ${r.frames.length === 1 ? "line" : "lines"} in ${whereIs(r.frames)}`;
  return out;
}

export const exceptionTitle = (e: IssueException) => [e.type, e.message].filter(Boolean).join(": ");

/** One error for a chat or a ticket: what, where, how often, and what it printed. */
export function asText(i: IssueView, link: string, printed?: string): string {
  const head = i.type && i.message ? `${i.type}: ${i.message}` : titleOf(i);
  const place = placeOf(i);
  return [
    head,
    place && `at ${place}`,
    `${i.serviceName} in ${i.environmentName}, ${times(i.count)}, first seen ${new Date(i.firstSeen).toISOString()}${i.firstIn ? ` in ${shaOf(i.firstIn)}` : ""}, last seen ${new Date(i.lastSeen).toISOString()}`,
    link,
    printed && `\n${printed}`,
  ]
    .filter(Boolean)
    .join("\n");
}

/** Whether the log has the lines, and why not. */
export function noLogs(e: Pick<IssueEvent, "deployment" | "stream"> | undefined): string | false {
  if (e?.stream === "otlp") return "OpenTelemetry reported it, so it is not in the logs";
  return e?.deployment ? false : "Its deployment is gone, and its logs with it";
}

export const STATUS_LABEL: Record<IssueStatus, string> = { open: "Open", resolved: "Resolved", ignored: "Ignored" };

/** "First seen 3d ago in a1b2c3". */
export const firstSeen = (i: IssueView, now: number) => `First seen ${ago(i.firstSeen, now)}${i.firstIn ? ` in ${shaOf(i.firstIn)}` : ""}`;

// ---------------------------------------------------------------- chart

export interface Bar {
  from: number;
  until: number;
  count: number;
}

/** The chart in at most `max` bars: hours of two weeks are too thin to point at. */
export function barsOf(c: { from: string; stepMs: number; counts: readonly number[] }, max: number): Bar[] {
  const per = Math.max(1, Math.ceil(c.counts.length / max));
  const start = Date.parse(c.from);
  const out: Bar[] = [];
  // Whole bars at the new end: the first one may be shorter.
  const head = c.counts.length % per;
  for (let i = head ? head - per : 0; i < c.counts.length; i += per)
    out.push({ from: start + Math.max(0, i) * c.stepMs, until: start + (i + per) * c.stepMs, count: c.counts.slice(Math.max(0, i), i + per).reduce((a, b) => a + b, 0) });
  return out;
}

/** Which deployments go in the time of the chart, each at its place from 0 to 1, oldest first. */
export function marksOf(deps: readonly IssueDeployment[], from: number, until: number): { d: IssueDeployment; at: number }[] {
  return deps
    .map((d) => ({ d, at: (Date.parse(d.createdAt) - from) / (until - from) }))
    .filter((m) => m.at >= 0 && m.at <= 1)
    .sort((a, b) => a.at - b.at);
}
