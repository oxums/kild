// What a moment on the band means: the stretches that can be restored, where a
// playhead may rest, why a moment can't be restored and which ones near it can,
// and the words for cost and state. Pure; tested in logic.test.ts.
import { bytes } from "@/lib/format";
import type { Moment } from "../logic";
import type { Backup } from "../types";
import type { PitrStatus, PitrTimeline } from "./api";
import { lengthText, rfc3339, shortStamp } from "./time";

const SECOND = 1000;
const MINUTE = 60 * SECOND;
const HOUR = 60 * MINUTE;
const DAY = 24 * HOUR;
const floorSec = (t: number) => Math.floor(t / SECOND) * SECOND;

/** A stretch in which every second can be restored. */
export interface Span {
  from: number;
  to: number;
  /** One moment only, less than a second long (a pinned base backup): the server's exact time. */
  exact?: Moment;
  /** The database sleeps or is stopped: nothing was written after this, the archive's exact end. */
  quiet?: { from: number; at: string };
}

export function spansOf(t: PitrTimeline | undefined, s: PitrStatus | undefined, now: number): Span[] {
  return (t?.windows ?? []).map((w): Span => {
    const from = floorSec(Date.parse(w.from)) + (/\.\d*[1-9]/.test(w.from) ? SECOND : 0);
    const mine = w.live && (!s?.chainId || s.chainId === w.chainId);
    const end = mine && s?.coveredAt && Date.parse(s.coveredAt) > Date.parse(w.to) ? s.coveredAt : w.to;
    const to = floorSec(Date.parse(end));
    if (to < from) return { from: Date.parse(w.from), to: Date.parse(w.from), exact: { targetTime: w.from, chainId: w.chainId } };
    if (mine && (s?.state === "asleep" || s?.state === "stopped") && now > to) return { from, to: now, quiet: { from: to, at: end } };
    return { from, to };
  });
}

export const spanAt = (t: number, spans: readonly Span[]) => spans.findLast((s) => t >= s.from && t <= s.to);
export const firstOf = (spans: readonly Span[]) => (spans.length ? Math.min(...spans.map((s) => s.from)) : null);
export const lastOf = (spans: readonly Span[]) => (spans.length ? Math.max(...spans.map((s) => s.to)) : null);

/** Where a playhead dropped at t comes to rest: t itself, else the nearest edge (dir 0) or the next one in a direction, so keys can cross a gap. */
export function settle(t: number, spans: readonly Span[], dir = 0): number | null {
  if (spanAt(t, spans)) return t;
  const before = spans.filter((s) => s.to < t).map((s) => s.to);
  const after = spans.filter((s) => s.from > t).map((s) => s.from);
  const a = before.length ? Math.max(...before) : null;
  const b = after.length ? Math.min(...after) : null;
  if (a === null || b === null) return a ?? b;
  if (dir) return dir > 0 ? b : a;
  return t - a <= b - t ? a : b;
}

/** The moment a key moves to (W3C APG slider keys), or null for other keys. */
export function keyMove(key: string, shift: boolean, t: number, spans: readonly Span[]): number | null {
  if (key === "Home") return firstOf(spans);
  if (key === "End") return lastOf(spans);
  const arrow = shift ? MINUTE : SECOND;
  const d = { ArrowRight: arrow, ArrowUp: arrow, ArrowLeft: -arrow, ArrowDown: -arrow, PageUp: HOUR, PageDown: -HOUR }[key];
  return d ? settle(floorSec(t) + d, spans, Math.sign(d)) : null;
}

export type Verdict =
  | { ok: true; moment: Moment; note?: string }
  /** offer: the nearest moments that can be restored instead. */
  | { ok: false; why: string; offer: number[] };

/** Whether t can be restored, and if not, why and what is near. */
export function judge(t: number, spans: readonly Span[], gaps: PitrTimeline["gaps"], tz: string, now: number): Verdict {
  const say = (x: number) => shortStamp(x, tz, now);
  const first = firstOf(spans);
  const last = lastOf(spans);
  if (first === null || last === null) return { ok: false, why: "Nothing can be restored yet: the first base backup isn't done.", offer: [] };
  if (t > now) return { ok: false, why: "That moment is in the future.", offer: [last] };
  const s = spanAt(t, spans);
  if (s?.exact) return { ok: true, moment: s.exact };
  if (s?.quiet && t > s.quiet.from) return { ok: true, moment: { targetTime: s.quiet.at }, note: `Nothing was written after ${say(s.quiet.from)}, so you get the same data.` };
  if (s) return { ok: true, moment: { targetTime: rfc3339(t, tz) } };
  if (t < first) return { ok: false, why: `That is older than the archive, which begins at ${say(first)}.`, offer: [first] };
  if (t > last) return { ok: false, why: `The archive reaches ${say(last)} so far.`, offer: [last] };
  const g = gaps.find((x) => t >= floorSec(Date.parse(x.from)) && t <= Date.parse(x.to) + SECOND);
  const offer = [settle(t, spans, -1), settle(t, spans, 1)].filter((x) => x !== null);
  return { ok: false, why: g ? gapText(g, tz, now) : "The archive has a gap there.", offer };
}

export const gapText = (g: PitrTimeline["gaps"][number], tz: string, now: number) =>
  `No moment between ${shortStamp(Date.parse(g.from), tz, now)} and ${shortStamp(Date.parse(g.to), tz, now)} can be restored. ${g.reason}`;

export interface QuickPick {
  label: string;
  /** null: there is no such moment; why says so. */
  t: number | null;
  /** Why it can't be picked. */
  why?: string;
  detail?: string;
}

/** People know what broke more often than when: just before the last deployment or console write. */
export function quickPicks(t: PitrTimeline | undefined, spans: readonly Span[], tz: string, now: number): QuickPick[] {
  const before = (kind: "deployment" | "write", label: string, none: string): QuickPick => {
    const m = t?.marks.filter((x) => x.kind === kind).sort((a, b) => Date.parse(b.at) - Date.parse(a.at))[0];
    return m ? { label, t: beforeMark(m.at), detail: m.detail ? `${m.text}: ${m.detail}` : m.text } : { label, t: null, why: none };
  };
  return [
    { label: "5 minutes ago", t: floorSec(now) - 5 * MINUTE },
    before("deployment", "Before the last deployment", "No deployment is in this environment's latest events."),
    before("write", "Before the last console write", "Nobody changed data in the explorer lately."),
  ].map((p: QuickPick) => {
    const v = p.t === null ? null : judge(p.t, spans, t?.gaps ?? [], tz, now);
    return v && !v.ok ? { ...p, why: v.why } : p;
  });
}

/** At most max things, evenly thinned out; pinned ones always stay, and the newest does. */
export function thin<T extends { pinned: boolean }>(xs: readonly T[], max: number): T[] {
  const every = Math.ceil(xs.length / max);
  return xs.filter((x, i) => x.pinned || (xs.length - 1 - i) % every === 0);
}

/** One second before an event. */
export const beforeMark = (at: string) => floorSec(Date.parse(at)) - SECOND;

/** The moment a base backup restores to by itself: when it ended. */
export const baseMoment = (b: Backup): Moment | undefined => (b.method === "base" && b.meta?.end_time ? { targetTime: b.meta.end_time, chainId: b.meta.chain } : undefined);

// ---------------------------------------------------------------- words

/** Bytes kept once a window is full, for any window (core/pitr estimate(), with the base interval read back out of it). */
export function totalFor(e: NonNullable<PitrStatus["estimate"]>, windowMs: number): number {
  const basesPerDay = e.baseBytes > 0 ? (e.perDay - e.logPerDay) / e.baseBytes : 0;
  if (basesPerDay <= 0) return e.total;
  const every = DAY / basesPerDay;
  return e.baseBytes * (Math.floor(windowMs / every + 1e-6) + 2) + (e.logPerDay * (windowMs + every)) / DAY;
}

/** "About 12gb a day, 90gb once 7 days are full, before compression." */
export function costText(e: PitrStatus["estimate"], windowMs: number): string {
  if (!e) return "Not enough writes measured yet to estimate the cost.";
  const w = lengthText(windowMs);
  return `About ${bytes(e.perDay)} a day, ${bytes(totalFor(e, windowMs))} once ${w} ${w.startsWith("1 ") ? "is" : "are"} full, before compression.`;
}

export type ChipTone = "ok" | "warn" | "idle";

/** The chip per state; none while recovery is off. */
export function chipOf(s: PitrStatus | undefined, tz: string, now: number): { tone: ChipTone; label: string; tip: string } | null {
  if (!s?.enabled || s.state === "off") return null;
  const p = s.problem;
  const why = (fallback: string) => (p ? [`${p.what}.`, p.why, p.fix].filter(Boolean).join(" ") : fallback);
  switch (s.state) {
    case "protected":
      return { tone: "ok", label: "Protected to the second", tip: s.earliest ? `Every second since ${shortStamp(Date.parse(s.earliest), tz, now)} can be restored, except in the gaps on its band.` : "Every second can be restored." };
    case "starting":
      return { tone: "warn", label: "Protection is starting", tip: why("The first base backup is running. Moments can be restored once it is done.") };
    case "behind":
      return { tone: "warn", label: "Archive is behind", tip: why("The database keeps its log until the archive catches up, up to a limit. Past the limit the archive gets a gap, and the database keeps running.") };
    case "attention":
      return { tone: "warn", label: "Protection needs you", tip: why("The archive can't run. Open the database's backups to see why.") };
    case "asleep":
      return { tone: "idle", label: "Protected, asleep", tip: "The database sleeps and writes nothing, so nothing is missing. The archive goes on when it wakes." };
    case "stopped":
      return { tone: "idle", label: "Protected, stopped", tip: "The database is not running and writes nothing. The archive goes on when it starts." };
  }
}
