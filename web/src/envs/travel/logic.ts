// What lies on the band, where the playhead comes to rest, and the page's words
// (the same ones as `kild environment travel`). Pure; tested in logic.test.ts.
import { explainSchedule } from "@/backups/logic";
import { shortStamp, since } from "@/backups/pitr/time";
import type { StepState } from "@/backups/types";
import type { HistoryEntry } from "../life/api";
import type { Ability, Deployed, Obstacle, Plan, Point, Row, Run, State } from "./api";

const SECOND = 1000;
const MINUTE = 60 * SECOND;
const HOUR = 60 * MINUTE;
const DAY = 24 * HOUR;
const ms = (iso: string) => Date.parse(iso);
const floorSec = (t: number) => Math.floor(t / SECOND) * SECOND;
/** "Postgres, Redis and 2 more" */
export const names = (l: readonly string[], most = 3) => {
  const [a, more] = l.length > most ? [l.slice(0, most - 1), l.length - most + 1] : [l, 0];
  const all = more ? [...a, `${more} more`] : a;
  return all.length < 2 ? (all[0] ?? "") : `${all.slice(0, -1).join(", ")} and ${all.at(-1)}`;
};
const many = (n: number, one: string, more = `${one}s`) => `${n} ${n === 1 ? one : more}`;

// ---------------------------------------------------------------- on the band

/** A stretch in which every second of something can be gone back to. */
export interface Span {
  from: number;
  to: number;
  /** Whose data is exactly of that second. The others have what the newest point before it has. */
  who: string[];
  /** That is all data there is. */
  all: boolean;
}

/** Those whose data would go back: what stays as it is does not count. */
export const withData = (s: State | undefined): Ability[] => s?.abilities.filter((a) => !a.stays) ?? [];

/**
 * The stretches in which every second can be reached. The end of an archive that
 * goes on moves with the clock. made: when the environment was, for one without
 * data, which needs neither points nor archives.
 */
export function spansOf(s: State | undefined, made: number | null, now: number): Span[] {
  const data = withData(s);
  if (s && !data.length) return made === null ? [] : [{ from: made, to: now, who: [], all: true }];
  const windows = data.flatMap((a) => a.windows.map((w) => ({ who: a.name, from: ms(w.from), to: ms(w.to) + (w.live ? Math.max(0, now - s!.read) : 0) }))).filter((w) => w.to > w.from);
  const edges = [...new Set(windows.flatMap((w) => [w.from, w.to]))].sort((a, b) => a - b);
  const out: Span[] = [];
  edges.slice(1).forEach((to, i) => {
    const from = edges[i]!;
    const who = [...new Set(windows.filter((w) => w.from <= from && w.to >= to).map((w) => w.who))];
    const last = out.at(-1);
    if (!who.length) return;
    if (last?.to === from && last.who.join() === who.join()) last.to = to;
    else out.push({ from, to, who, all: who.length === data.length });
  });
  return out;
}

export const donePoints = (s: State | undefined): Point[] => s?.points.filter((p) => p.state === "done") ?? [];
/** The moments of backups, oldest first, for data that can't be in a point and has no archive. */
export const backupTimes = (s: State | undefined): number[] => [...new Set(withData(s).flatMap((a) => (a.way === "backup" ? a.backups.map(ms) : [])))].sort((a, b) => a - b);
const near = (t: number, all: readonly number[]) => all.reduce<number | null>((best, x) => (best === null || Math.abs(x - t) < Math.abs(best - t) ? x : best), null);

/** What the band has: the spans, and the moments of the points and backups, oldest first. */
export interface Reach {
  spans: readonly Span[];
  points: readonly number[];
}

/**
 * Where a playhead that was dragged to t comes to rest: on a point that is close,
 * at t where every second can be reached, and else on the nearest point. free (a
 * key is held): at t. dragging: at t until a point is close.
 */
export function restAt(t: number, r: Reach, snap: number, o: { free?: boolean; dragging?: boolean } = {}): number | null {
  if (o.free) return t;
  const p = near(t, r.points);
  if (p !== null && Math.abs(p - t) <= snap) return p;
  if (o.dragging || r.spans.some((s) => t >= s.from && t <= s.to)) return t;
  return near(t, [...r.points, ...r.spans.flatMap((s) => [Math.ceil(s.from / SECOND) * SECOND, floorSec(s.to)])]);
}

export const firstOf = (r: Reach): number | null => [r.points[0], r.spans[0]?.from].reduce<number | null>((a, b) => (b === undefined ? a : a === null ? b : Math.min(a, b)), null);
export const lastOf = (r: Reach): number | null => [r.points.at(-1), r.spans.at(-1)?.to].reduce<number | null>((a, b) => (b === undefined ? a : a === null ? b : Math.max(a, b)), null);

/** The moment a key moves to: arrows from point to point (a second where there are none), with Shift a minute, Page an hour; null for other keys. */
export function keyMove(key: string, shift: boolean, t: number, r: Reach): number | null {
  const [first, last] = [firstOf(r), lastOf(r)];
  if (first === null || last === null) return null;
  if (key === "Home") return first;
  if (key === "End") return last;
  const dir = { ArrowRight: 1, ArrowUp: 1, PageUp: 1, ArrowLeft: -1, ArrowDown: -1, PageDown: -1 }[key];
  if (!dir) return null;
  const page = key.startsWith("Page");
  if (!page && !shift && r.points.length) return (dir > 0 ? r.points.find((p) => p > t) : r.points.findLast((p) => p < t)) ?? (dir > 0 ? last : first);
  return Math.min(last, Math.max(first, floorSec(t) + dir * (page ? HOUR : shift ? MINUTE : SECOND)));
}

/** Things closer together than gap become one group, in their order. */
export function groups<T>(xs: readonly T[], at: (x: T) => number, gap: number): T[][] {
  const out: T[][] = [];
  for (const x of [...xs].sort((a, b) => at(a) - at(b))) {
    const g = out.at(-1);
    if (g && at(x) - at(g.at(-1)!) < gap) g.push(x);
    else out.push([x]);
  }
  return out;
}

/** What happened to the environment: a deployment, or settings that changed. */
export interface Happened {
  key: string;
  at: number;
  kind: "deploy" | "change";
  text: string;
  /** The settings it is about; 0: several. */
  revision: number;
  /** The moment right before it: what ran until then was stopped or replaced after that. */
  before: number;
  /** before is a point that was taken for it, which has the data of exactly then. */
  own?: boolean;
}

/** What was made together: one click on Deploy. */
const TOGETHER = 5 * SECOND;
/** Whether anything of a deployment ran. One that ended early keeps the step it was at (core/deploy). */
const ran = (d: Deployed) => !["queued", "waiting", "building", "skipped"].includes(d.state) && !(gaveUp(d) && ["", "gate", "dependency", "build"].includes(d.step ?? ""));
const gaveUp = (d: Deployed) => d.state === "failed" || d.state === "cancelled";
/** How the server names what it applied as soon as it was staged (core/api/ops_envs_instant.go): that deletes nothing. */
const AT_ONCE = "Applied at once: ";

/** Deployments and settings changes, oldest first; those of one click are one. */
export function happened(changes: readonly HistoryEntry[], deployed: readonly Deployed[], points: readonly Point[], nameOf: (resourceId: string) => string | undefined): Happened[] {
  const own = new Map(points.filter((p) => p.state === "done" && p.deploymentId).map((p) => [p.deploymentId!, ms(p.at)]));
  const out = groups(deployed.filter(ran), (d) => ms(d.createdAt), TOGETHER).map((g): Happened => {
    const at = ms(g[0]!.createdAt);
    // The settings it deployed were made a moment before it.
    const start = Math.min(at, ...changes.map((r) => ms(r.createdAt)).filter((t) => Math.abs(t - at) < TOGETHER));
    const taken = g.flatMap((d) => own.get(d.id) ?? []);
    const who = [...new Set(g.map((d) => nameOf(d.resourceId)).filter((n) => n !== undefined))];
    const gone = [...new Set(g.flatMap((d) => d.deleted ?? []))];
    const title = g.length === 1 ? g[0]!.title : "";
    // Another change right before the one it deploys may have deleted something, too.
    const early = gone.length > 0 || changes.some((r) => ms(r.createdAt) < at && at - ms(r.createdAt) < TOGETHER && !g.some((d) => d.revision === r.number) && !r.message?.startsWith(AT_ONCE));
    return {
      key: g[0]!.id, at, kind: "deploy", text: `${g.every(gaveUp) ? "Tried to deploy" : "Deployed"}${who.length ? ` ${names(who)}` : ""}${gone.length ? `, deleted ${names(gone)}` : ""}${title ? `: ${title}` : ""}`,
      revision: g.every((d) => d.revision === g[0]!.revision) ? g[0]!.revision : 0,
      // While it waited and was built, what ran before it went on. What it deleted did not: its own point is without that, too.
      before: early ? floorSec(start) - SECOND : taken.length ? Math.min(...taken) : floorSec(Math.min(...g.map((d) => (d.deployStartedAt ? ms(d.deployStartedAt) : start)))) - SECOND,
      own: !early && taken.length > 0,
    };
  });
  for (const r of changes) {
    const at = ms(r.createdAt);
    if (r.number > 1 && !out.some((d) => d.kind === "deploy" && Math.abs(d.at - at) < TOGETHER)) out.push({ key: `r${r.number}`, at, kind: "change", text: r.message || `Revision ${r.number}`, revision: r.number, before: floorSec(at) - SECOND });
  }
  return out.sort((a, b) => a.at - b.at);
}

/** The moment right before the settings that were made at t. */
export function beforeOf(past: readonly Happened[], t: number): number {
  const h = past.find((h) => Math.abs(h.at - t) < TOGETHER);
  return h?.own ? h.before : floorSec(t) - SECOND;
}

/**
 * The last moment at which it was as revision n left it, which was made at t: right
 * before the revision after it, which was made at next, or before an older version
 * was deployed again. Not while the next is still being built: what that one deleted
 * is gone by then. null: it still is so.
 */
export function lastOfThose(past: readonly Happened[], n: number, t: number, next = Infinity): number | null {
  const old = past.find((h) => h.kind === "deploy" && h.at - t >= TOGETHER && h.revision !== n && next - h.at >= TOGETHER);
  const end = Math.min(old?.before ?? Infinity, floorSec(next) - SECOND); // the older one may have waited until after the next
  return end === Infinity ? null : Math.max(end, t + 1); // never before those settings
}

export interface QuickPick {
  label: string;
  t: number | null;
  /** Why there is none. */
  why?: string;
}

const UNITS: Record<string, [number, string]> = { m: [MINUTE, "minute"], h: [HOUR, "hour"], d: [DAY, "day"], w: [7 * DAY, "week"] };

/** The chips of ui.travel.quick_picks: "deploy", or a time such as 1h or 1d. A time is the moment nearest to it that can be reached, and says how long ago that really is. unread: why nobody knows the deployments. */
export function picksOf(text: string, r: Reach, past: readonly Happened[], now: number, unread = ""): QuickPick[] {
  const all = text.split(",").flatMap((x): QuickPick[] => {
    const k = x.trim();
    if (k === "deploy") {
      const d = past.findLast((h) => h.kind === "deploy");
      const first = firstOf(r);
      const why = !d ? unread || "Nothing was deployed yet." : first === null || d.before < first ? "There is no point from before it." : undefined;
      return [{ label: "Before the last deployment", t: why ? null : d!.before, why }];
    }
    const [, n = "", u = ""] = /^(\d+)\s*([mhdw])$/.exec(k) ?? [];
    const unit = UNITS[u];
    if (!unit || !Number(n)) return [];
    const ago = Number(n) * unit[0];
    const t = floorSec(now) - ago;
    const at = restAt(t, r, 0);
    const close = at === null || Math.abs(at - t) <= ago / 10;
    return [{ label: close ? `${Number(n) === 1 && u === "h" ? "An hour" : Number(n) === 1 ? `A ${unit[1]}` : many(Number(n), unit[1])} ago` : since(now - at), t: at, why: at === null ? "There is no point yet." : undefined }];
  });
  return all.filter((p, i) => p.t === null || all.findIndex((q) => q.t === p.t) === i);
}

// ---------------------------------------------------------------- words

/** "40 s", "32 min", "3 h 5 min", "2 days" */
export function lag(d: number): string {
  const s = Math.round(d / SECOND);
  if (s < 60) return `${s} s`;
  if (s < 3600) return `${Math.floor(s / 60)} min`;
  if (s < 172_800) return `${Math.floor(s / 3600)} h${s % 3600 >= 60 ? ` ${Math.floor((s % 3600) / 60)} min` : ""}`;
  return `${Math.floor(s / 86_400)} days`;
}

const EVERY: Record<string, string> = { "": "By hand", hourly: "Every hour", daily: "Every day", weekly: "Every week" };
/** When points are taken. "Every day" is at midnight, on the clock of the environment's backups. */
export function scheduleText(s: string): string {
  const e = EVERY[s] === undefined ? explainSchedule(s, "UTC") : null;
  return EVERY[s] ?? (e?.ok ? e.text.replace(/ UTC$/, "") : s);
}

const REASON: Record<Point["reason"], string> = { schedule: "Scheduled", manual: "By hand", deploy: "Before a deployment", switch: "Before going back", undo: "Before an undo" };
export const pointName = (p: Pick<Point, "name" | "reason">) => p.name || REASON[p.reason];
export const pointBytes = (p: Point) => p.parts.reduce((n, x) => n + (x.bytes ?? 0), 0);
/** What a point lacks, for a warning; "" when it has all. */
export const lacks = (p: Point) =>
  p.missed.length ? `Without ${names(p.missed.map((m) => m.name))}: ${p.missed[0]!.why}` : p.wide ? `Its data is from ${lag(p.spreadMs)}, not from one moment.` : "";

export type Tone = "ok" | "plain" | "warn" | "danger";

/** When the data is from, seen from the moment that was asked for. */
export function dataText(row: Pick<Row, "at" | "source">, at: string, tz: string, now: number): string {
  if (!row.at) return "";
  const early = Math.round((ms(at) - ms(row.at)) / SECOND) * SECOND;
  const when = early > 0 ? `${shortStamp(ms(row.at), tz, now)} · ${lag(early)} earlier` : "exactly then";
  return row.source === "backup" ? `backup of ${early > 0 ? when : shortStamp(ms(row.at), tz, now)}` : when;
}

/** Whether something has data that goes with it. */
export const holds = (r: Pick<Row, "kind" | "volumes">) => !!r.volumes?.length || ["kv", "bucket", "queue", "vm"].includes(r.kind);

/** What becomes of one resource, in place. */
export function rowText(r: Row, at: string, tz: string, now: number): { tone: Tone; text: string } {
  switch (r.does) {
    case "returns":
      return { tone: r.source === "backup" ? "warn" : "ok", text: dataText(r, at, tz, now) };
    case "comes_back":
      return { tone: "ok", text: ["is back", dataText(r, at, tz, now)].filter(Boolean).join(", ") };
    case "removed":
      return { tone: "warn", text: holds(r) ? "goes away, with its data" : "goes away" };
    case "stays":
      return { tone: "plain", text: "stays as it is" };
    case "empty":
      return { tone: "warn", text: "starts without data" };
    case "settings":
      return { tone: "plain", text: r.runs === "then" || r.runs === "build" ? "as it was then" : "its settings" };
    case "left_out":
      return { tone: "plain", text: r.why ? "stays out" : "stays out: not in today's settings" };
    default:
      return { tone: "danger", text: "can't go back" };
  }
}

/** It runs today and is not started then. Its note says so and why, in these words (core/timetravel/plan.go, ran). */
export const notStarted = (r: Pick<Row, "notes">) => !!r.notes?.some((n) => n.includes("so it is not started"));

/** What goes away in place: "Removes Files and Media, with their data" */
export const removesText = (l: readonly { name: string; data: boolean }[]) => (l.length ? `Removes ${names(l.map((x) => x.name), 6)}${l.some((x) => x.data) ? (l.length > 1 ? ", with their data" : ", with its data") : ""}` : "");

/** Under a row: its version and how it starts, when that is not what one expects. */
export function rowDetail(r: Row): string {
  const sha = r.commitSha && r.commitSha.length >= 7 ? ` (${r.commitSha.slice(0, 7)})` : "";
  const version = { same: "", then: r.does === "settings" && !sha ? "" : `runs the version of then${sha}`, build: `its version of then is built again${sha}`, missing: `its version of then is gone${sha}` }[r.runs ?? "same"];
  const starts = notStarted(r) ? "" : { running: "", paused: "stays paused", stopped: "is not started" }[r.starts ?? "running"];
  return [version, starts].filter(Boolean).join(", ");
}

/** The rows a person has to read; those somebody marked to stay as they are; those that only follow. */
export function sortRows(rows: readonly Row[]): { data: Row[]; stays: Row[]; rest: Row[] } {
  const weight: Record<Row["does"], number> = { blocked: 0, removed: 1, empty: 2, comes_back: 3, returns: 4, stays: 5, left_out: 6, settings: 7 };
  const quiet = (does: Row["does"]) => (r: Row) => r.does === does && !r.notes?.length && !r.why && r.runs !== "missing";
  const [stays, rest] = [quiet("stays"), quiet("settings")];
  const by = (a: Row, b: Row) => weight[a.does] - weight[b.does] || a.name.localeCompare(b.name);
  return { data: rows.filter((r) => !stays(r) && !rest(r)).sort(by), stays: rows.filter(stays).sort(by), rest: rows.filter(rest).sort(by) };
}

interface InWay {
  code: string;
  why: string;
  fix: string;
  /** Only this way; both without it. */
  way?: "back" | "copy";
  who: string[];
  /** Of these, what can't go back itself. */
  rows: Row[];
  /** The nearest moments that work. */
  near: string[];
}

/** What is in the way, each once: in both ways, or in one of them. The same of several is one. */
export function obstacles(p: Plan): InWay[] {
  const key = (o: Obstacle) => `${o.code}|${o.resourceId ?? ""}|${o.why}`;
  const [back, copy] = [p.back.problems, p.copy.problems];
  const both = new Set(copy.map(key));
  const mine = new Set(back.map(key));
  const out = new Map<string, InWay>();
  const add = (o: Obstacle, way?: "back" | "copy") => {
    const row = p.rows.find((r) => r.resourceId === o.resourceId && r.does === "blocked");
    const near = [row?.before, row?.after].filter((x) => x !== undefined && x !== null);
    const k = [o.code, o.why, o.fix, way, ...near].join("|");
    const g = out.get(k) ?? { code: o.code, why: o.why, fix: o.fix, way, who: [], rows: [], near };
    if (o.name) g.who.push(o.name);
    if (row) g.rows.push(row);
    out.set(k, g);
  };
  for (const o of back) add(o, both.has(key(o)) ? undefined : "back");
  for (const o of copy) if (!mine.has(key(o))) add(o, "copy");
  return [...out.values()];
}

/** What going back to at in place takes away: what was written since, by when. l: what goes back, and of when its data is. */
export function lost(l: readonly { name: string; at?: string | null; pointId?: string }[], at: string, tz: string, now: number): string {
  const by = new Map<string, { at: number; who: string[] }>();
  for (const r of l) {
    if (!r.at) continue;
    const key = r.pointId || r.at; // what one point has of each is milliseconds apart
    const g = by.get(key);
    by.set(key, { at: Math.min(g?.at ?? Infinity, ms(r.at)), who: [...(g?.who ?? []), r.name] });
  }
  const said = new Map<string, string[]>(); // an archive has the second a point was taken at, too
  for (const g of by.values()) said.set(shortStamp(g.at, tz, now), [...(said.get(shortStamp(g.at, tz, now)) ?? []), ...g.who]);
  // Everything since that very moment: that goes without saying.
  return said.size === 1 && said.has(shortStamp(ms(at), tz, now)) ? names([...said.values()][0]!) : [...said].map(([after, who]) => `${names(who)} after ${after}`).join(", ");
}

// ---------------------------------------------------------------- a run

/** Something still happens, or waits to be switched. */
export const openRun = (r: Pick<Run, "state">) => r.state === "preparing" || r.state === "ready" || r.state === "switching" || r.state === "undoing";
/** Nothing that runs was touched yet. */
export const canStop = (r: Pick<Run, "state">) => r.state === "preparing" || r.state === "ready";
export const canUndo = (r: Run, now: number) => r.state === "done" && r.mode === "back" && !!r.undoUntil && ms(r.undoUntil) > now;
/** The way back that has to be undone before this one: it was made on top of it. */
export const undoFirst = (runs: readonly Run[], r: Run) => runs.find((x) => x.mode === "back" && x.state === "done" && ms(x.createdAt) > ms(r.createdAt));

/**
 * The runs to tell about, newest first: the open one; else the newest that made a
 * copy or did not work, for as long as ui.travel.news_for says, and the last way
 * back for as long as it can be undone, whatever was tried after it.
 */
export function noticesOf(runs: readonly Run[] = [], now: number, news: number, hidden: readonly string[] = []): Run[] {
  const open = runs.find(openRun);
  if (open) return [open];
  const back = runs.findIndex((r) => r.mode === "back" && r.state === "done"); // an older one can only be undone after it
  const told = (back < 0 ? runs : runs.slice(0, back)).find((r) => (r.state === "failed" || (r.state === "done" && r.mode === "copy")) && now - ms(r.doneAt ?? r.updatedAt) < news);
  return [told, runs[back]].filter((r) => r !== undefined).filter((r) => !hidden.includes(r.id) && (r === told || canUndo(r, now)));
}

/** Why somebody can't do something here, for its button; false: they can. */
export type Denied = Record<"edit" | "take" | "undo" | "back" | "copy", string | false>;
export function deniedOf(s: State | undefined, guarded = false): Denied {
  const off = s?.enabled === false && "Time travel is off (timetravel.enabled)";
  const edit = s?.canEdit === false && "You need edit rights on this environment";
  const undo = s?.canGoBack === false && (guarded ? "It is protected: you need edit and deploy rights, and the right to manage it" : "You need edit and deploy rights on this environment");
  return { edit, take: off || edit, undo, back: off || undo, copy: off || undo || (s?.canCopy === false && "You need the right to add environments to this project") };
}

const ready = (r: Run) => r.items.filter((i) => i.state === "ready").length;

/** Where a run is, in a word. */
export const runWord = (r: Run): string =>
  ({ preparing: "Copying", ready: "Ready", switching: r.mode === "copy" ? "Starting" : "Switching", undoing: "Undoing", done: "Done", undone: "Undone", failed: "Failed", aborted: "Stopped" })[r.state];

/** One line for the bars. */
export function runLine(r: Run, tz: string, now: number): string {
  const at = shortStamp(ms(r.at), tz, now);
  const copy = r.mode === "copy";
  switch (r.state) {
    case "preparing":
      return `${copy ? "Copying" : "Going back to"} ${at}${r.items.length ? ` · ${ready(r)} of ${r.items.length} ready` : ""}`;
    case "ready":
      return `Ready to go back to ${at}`;
    case "switching":
      return copy ? `Starting the copy of ${at}` : `Going back to ${at} · ${stepText(r).toLowerCase()}`;
    case "undoing":
      return "Undoing";
    case "done":
      return copy ? `${r.intoName} is ready` : `Went back to ${at}`;
    case "undone":
      return `Undone: ${at}`;
    case "aborted":
      return `Stopped: ${at}`;
    default:
      return copy ? `The copy of ${at} was not made` : `Going back to ${at} did not work`;
  }
}

const stepText = (r: Run) => ({ stop: "Stops", point: "Keeps what is there", apply: "Switches", start: "Starts" })[r.step ?? "stop"];

/** What a run says of itself, under its title. */
export function runText(r: Run): string {
  const copy = r.mode === "copy";
  switch (r.state) {
    case "preparing":
      return "Every copy is made and checked first. Nothing that runs is touched.";
    case "ready":
      return "Every copy is ready. Nothing was changed yet.";
    case "switching":
      return copy ? "The copy starts." : "It stops, switches, and starts again.";
    case "undoing":
      return "It goes back to how it was.";
    case "done":
      return r.error ? "An undo did not work, and changed nothing." : "";
    case "undone":
      return "It is as it was before.";
    case "aborted":
      return "Nothing was changed.";
    default:
      return copy ? "There is no copy." : "The environment is as it was before.";
  }
}

export interface Step {
  name: string;
  label: string;
  state: StepState;
  message: string;
  /** What did not start: its logs say why. */
  failed?: { resourceId: string; deploymentId: string };
}

const ITEM: Record<Run["items"][number]["state"], [StepState, string]> = { waiting: ["pending", ""], copying: ["running", "Copying"], checking: ["running", "Checking"], ready: ["done", ""], failed: ["failed", ""] };
const SERVICE: Record<Run["services"][number]["state"], [StepState, string]> = { waiting: ["pending", ""], stopped: ["running", "Stopped"], starting: ["running", "Starting"], running: ["done", ""], paused: ["skipped", "Paused"], failed: ["failed", ""], gone: ["skipped", "Goes away"] };

/** Copies first, then what stops and starts again. The services count only once their turn came. */
export function stepsOf(r: Run, tz: string, now: number): Step[] {
  const over = !openRun(r);
  const before = r.state === "undone" || (r.state === "failed" && !!r.downFrom); // everything is again as it was
  const items = r.items.map((i): Step => {
    const [state, text] = ITEM[i.state];
    const cut = over && state === "running"; // it ended in the middle of it
    const said = i.message === r.error?.why ? "" : i.message; // the card above says it
    const from = before ? "As before" : i.at ? dataText({ at: i.at, source: i.source === "none" ? undefined : i.source }, r.at, tz, now) : i.source === "none" ? "Starts without data" : "";
    return { name: `i:${i.resourceId}`, label: `Data of ${i.name}`, state: cut ? "skipped" : state, message: cut ? "Not finished" : said || text || (state === "failed" ? "" : from) };
  });
  const turn = r.state === "switching" || r.state === "undoing" || r.state === "done" || r.state === "undone" || !!r.downFrom;
  const services = r.services.map((s): Step => {
    // Nothing starts it any more; one that waits for something says so.
    const idle = over && (s.state === "stopped" || (s.state === "waiting" && !s.message));
    const [state, text] = !turn ? (["pending", ""] as const) : idle ? (["skipped", "Not started"] as const) : SERVICE[s.state];
    return { name: `s:${s.resourceId}`, label: s.name, state, message: (turn && s.message) || (before && (state === "done" || idle) ? "As before" : text), failed: state === "failed" && s.deploymentId ? { resourceId: s.resourceId, deploymentId: s.deploymentId } : undefined };
  });
  return [...items, ...services];
}

/** How long the services were down, or have been so far; null when they were not. */
export const downFor = (r: Run, now: number): number | null => (r.downFrom ? Math.max(0, (r.downTo ? ms(r.downTo) : now) - ms(r.downFrom)) : null);

/** The last measured time that going back took down an environment. */
export const lastDown = (runs: readonly Run[]): number | null => {
  const r = runs.find((x) => x.mode === "back" && x.downFrom && x.downTo);
  return r ? downFor(r, 0) : null;
};

/** The name a copy gets by itself, as the server makes it: one that is taken gets a number. */
export function copyName(env: string, at: number, tz: string, taken: readonly string[] = []): string {
  const parts = new Intl.DateTimeFormat("en-GB", { timeZone: tz, day: "numeric", month: "short", hour: "2-digit", minute: "2-digit", hourCycle: "h23" }).formatToParts(at);
  const part = (t: string) => parts.find((p) => p.type === t)?.value ?? "";
  const tail = ` ${part("day")} ${part("month").slice(0, 3)} ${part("hour")}:${part("minute")}`;
  const name = env.slice(0, 60 - tail.length).trimEnd() + tail;
  for (let n = 1; ; n++) if (n === 1 ? !taken.includes(name) : !taken.includes(`${name} ${n}`)) return n === 1 ? name : `${name} ${n}`;
}
