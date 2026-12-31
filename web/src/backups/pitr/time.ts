// Wall-clock moments to the second. A wall time is 0, 1 or 2 instants: clocks
// that go forward skip an hour, clocks that go back repeat one. gates/time.ts
// fromZoned picks one silently, which is not good enough for "restore to".
import { offset } from "@/gates/time";

const DAY = 86_400_000;
const WALL = /^(\d{4})-(\d{2})-(\d{2})T(\d{2}):(\d{2})(?::(\d{2}))?/;

/** The wall time read as if it were UTC; null when it isn't a date and time. */
function wallMs(wall: string): number | null {
  const m = WALL.exec(wall);
  if (!m) return null;
  const [y = 0, mo = 1, d = 1, h = 0, mi = 0, s = 0] = m.slice(1).map((x) => Number(x ?? 0));
  const t = Date.UTC(y, mo - 1, d, h, mi, s);
  // Rolled over (30 February) or a year still being typed (0002): not a moment.
  return new Date(t).toISOString().slice(0, 16) === m[0].slice(0, 16) ? t : null;
}

/** Every instant that shows as "2026-10-25T02:30:15" on tz's clocks, oldest first; null for something that isn't a time. */
export function instantsOf(wall: string, tz: string): number[] | null {
  const w = wallMs(wall);
  if (w === null) return null;
  // Offsets in force around that time: a change is always within a day of it.
  const offs = new Set([w - DAY, w, w + DAY].map((t) => offset(t, tz)));
  return [...offs].map((o) => w - o).filter((t) => offset(t, tz) === w - t).sort((a, b) => a - b);
}

/** For a skipped wall time: the last second before the clocks change, and the first one after. */
export function skippedEdges(wall: string, tz: string): [before: number, after: number] | null {
  const w = wallMs(wall);
  if (w === null) return null;
  let lo = Math.floor((w - DAY) / 1000);
  let hi = Math.floor((w + DAY) / 1000);
  const next = offset(hi * 1000, tz);
  if (offset(lo * 1000, tz) === next) return null;
  while (hi - lo > 1) {
    const mid = Math.floor((lo + hi) / 2);
    if (offset(mid * 1000, tz) === next) hi = mid;
    else lo = mid;
  }
  return [lo * 1000, hi * 1000];
}

/** "2026-12-21T14:02:07" on tz's clocks, for <input type="datetime-local" step="1">. */
export const toWall = (t: number, tz: string) => new Date(Math.floor(t / 1000) * 1000 + offset(t, tz)).toISOString().slice(0, 19);

/** "+01:00" */
export function offsetText(t: number, tz: string): string {
  const m = Math.round(offset(t, tz) / 60_000);
  const two = (n: number) => String(n).padStart(2, "0");
  return `${m < 0 ? "-" : "+"}${two(Math.floor(Math.abs(m) / 60))}:${two(Math.abs(m) % 60)}`;
}

/** RFC 3339 with the zone's offset: "2026-12-21T14:02:07+01:00". */
export const rfc3339 = (t: number, tz: string) => toWall(t, tz) + offsetText(t, tz);

const fmts = new Map<string, Intl.DateTimeFormat>();
function fmt(tz: string, day: "" | "day" | "year") {
  const k = `${tz}|${day}`;
  let f = fmts.get(k);
  if (!f) {
    f = new Intl.DateTimeFormat(undefined, { timeZone: tz, hour: "2-digit", minute: "2-digit", second: "2-digit", hourCycle: "h23", ...(day && { day: "numeric", month: "short", ...(day === "year" ? { year: "numeric" } : { weekday: "short" }) }) });
    fmts.set(k, f);
  }
  return f;
}
/** "14:02:07" */
export const clock = (t: number, tz: string) => fmt(tz, "").format(t);
/** "Mon 21 Dec, 14:02:07"; with its year instead of the weekday when that is another one than now's. */
export const stamp = (t: number, tz: string, now = Date.now()) => fmt(tz, toWall(t, tz).slice(0, 4) === toWall(now, tz).slice(0, 4) ? "day" : "year").format(t);
/** The time alone today, with its day otherwise; with its offset in the hour that clocks going back repeat. */
export function shortStamp(t: number, tz: string, now: number): string {
  const wall = toWall(t, tz);
  const s = wall.slice(0, 10) === toWall(now, tz).slice(0, 10) ? clock(t, tz) : stamp(t, tz, now);
  return instantsOf(wall, tz)?.length === 2 ? `${s} ${offsetText(t, tz)}` : s;
}

/** "12 s ago", "4 min ago", "3 h ago", "2 days ago". */
export function since(ms: number): string {
  const s = Math.max(0, Math.floor(ms / 1000));
  if (s < 60) return `${s} s ago`;
  if (s < 3600) return `${Math.floor(s / 60)} min ago`;
  if (s < 172_800) return `${Math.floor(s / 3600)} h ago`;
  return `${Math.floor(s / 86_400)} days ago`;
}

/** A length of time in words: "7 days", "36 hours". */
export function lengthText(ms: number): string {
  const h = Math.round(ms / 3_600_000);
  if (h % 24 === 0) return h === 24 ? "1 day" : `${h / 24} days`;
  return h === 1 ? "1 hour" : `${h} hours`;
}
