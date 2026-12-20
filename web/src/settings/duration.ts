// Time settings in the unit people think in: "10 s", "5 min", "1 d" rather than
// 10000 ms. Storage never changes (kind "duration" is ms; int/float settings keep
// their declared unit); these helpers convert for display, parse what is typed back
// ("90s", "5m", "1h 30m", or a plain number in the shown unit) and build the
// human snap ladder the sliders move along (1, 2, 5, 10, 15, 30 s, 1, 2, 5 min…),
// as Grafana's refresh picker and macOS Energy Saver's sleep slider do.

export type TimeUnit = "ms" | "s" | "min" | "h" | "d";

export const UNIT_MS: Record<TimeUnit, number> = { ms: 1, s: 1000, min: 60_000, h: 3_600_000, d: 86_400_000 };
const LARGEST_FIRST: TimeUnit[] = ["d", "h", "min", "s", "ms"];
const NAMES: Record<TimeUnit, string> = { ms: "millisecond", s: "second", min: "minute", h: "hour", d: "day" };

// Declared units (config.UnitOf) that mean a time, in ms per stored unit.
const BASES: Record<string, number> = { ms: 1, s: 1000, sec: 1000, seconds: 1000, min: 60_000, minutes: 60_000, h: 3_600_000, hours: 3_600_000, d: 86_400_000, days: 86_400_000 };

// What can be typed after a number.
const WORDS: Record<string, number> = {
  ms: 1, msec: 1, msecs: 1, millisecond: 1, milliseconds: 1,
  s: 1000, sec: 1000, secs: 1000, second: 1000, seconds: 1000,
  m: 60_000, min: 60_000, mins: 60_000, minute: 60_000, minutes: 60_000,
  h: 3_600_000, hr: 3_600_000, hrs: 3_600_000, hour: 3_600_000, hours: 3_600_000,
  d: 86_400_000, day: 86_400_000, days: 86_400_000,
  w: 604_800_000, wk: 604_800_000, week: 604_800_000, weeks: 604_800_000,
};

// Float noise (0.3 * 1000) never reaches the screen or the store.
const clean = (n: number) => +n.toFixed(3);

/** Milliseconds in one stored unit of a time setting, or undefined when the setting isn't a time. */
export function timeBase(def: { kind: string; unit?: string }): number | undefined {
  if (def.kind === "duration") return 1;
  if (def.kind !== "int" && def.kind !== "float") return undefined;
  return def.unit ? BASES[def.unit] : undefined;
}

/** A stored value in ms. */
export const toMs = (stored: number, base: number) => clean(stored * base);

/** ms back to a stored value: whole for int and duration settings. */
export function fromMs(ms: number, base: number, kind: string): number {
  const v = ms / base;
  return kind === "float" ? +v.toFixed(6) : Math.round(v);
}

/**
 * The unit a value reads best in: the largest one it is a whole number of ("1 d",
 * "90 min", "45 s"); past a second with ms left over, seconds with decimals
 * ("1.5 s"); ms only under a second. Never smaller than the stored unit.
 */
export function unitFor(ms: number, base = 1): TimeUnit {
  const a = Math.abs(ms);
  for (const u of LARGEST_FIRST) {
    if (u === "ms" || UNIT_MS[u] < base) break;
    if (a >= UNIT_MS[u] && a % UNIT_MS[u] === 0) return u;
  }
  return a >= 1000 || a === 0 || base >= 1000 ? smallest(base) : "ms";
}

// The smallest unit a stored value can show in (seconds at least, unless stored finer and under a second).
function smallest(base: number): TimeUnit {
  return LARGEST_FIRST.filter((u) => u !== "ms" && UNIT_MS[u] <= Math.max(base, 1000)).at(0) ?? "s";
}

/** The number for ms in unit u, exact to the ms: "1.5", "90". */
export const numberIn = (ms: number, u: TimeUnit) => String(clean(ms / UNIT_MS[u]));

/** "1.5 s", "10 min", "1 d". */
export function formatTime(ms: number, base = 1): string {
  const u = unitFor(ms, base);
  return `${numberIn(ms, u)} ${u}`;
}

/** The full word for a unit and amount, for tooltips and screen readers: "1 day", "90 minutes". */
export function spokenTime(ms: number, base = 1): string {
  const u = unitFor(ms, base);
  const n = clean(ms / UNIT_MS[u]);
  return `${n} ${NAMES[u]}${n === 1 ? "" : "s"}`;
}

/**
 * What was typed, in ms: a plain number means the unit shown (`unit`); otherwise
 * number+unit pairs, summed ("90s", "5m", "1.5h", "1h 30m", "2 days", "1w").
 * undefined when it can't be read.
 */
export function parseTime(text: string, unit: TimeUnit): number | undefined {
  const t = text.trim().toLowerCase();
  if (!t) return undefined;
  if (/^(\d+(\.\d*)?|\.\d+)$/.test(t)) return clean(Number(t) * UNIT_MS[unit]);
  const re = /(\d+(?:\.\d*)?|\.\d+)\s*([a-z]+)\s*/y;
  let total = 0;
  let end = 0;
  let m: RegExpExecArray | null;
  while ((m = re.exec(t))) {
    const mult = WORDS[m[2]!];
    if (mult === undefined) return undefined;
    total += Number(m[1]) * mult;
    end = re.lastIndex;
  }
  return end === t.length ? clean(total) : undefined;
}

/** ui.forms.duration.steps ("1s, 2s, 5m") as ms, ascending; unreadable entries are skipped. */
export function parseLadder(text: string): number[] {
  const out = text
    .split(",")
    .map((t) => parseTime(t, "s"))
    .filter((n): n is number => n !== undefined && n > 0);
  return [...new Set(out)].sort((a, b) => a - b);
}

// Below this many stops a narrow range (2 to 10 s) walks in whole units instead (2, 3, 4… s).
const FEW_STOPS = 6;

/**
 * The stops a slider over [lo, hi] (ms) snaps to: the ladder's values inside the
 * range plus both ends. A range the ladder barely covers walks in whole steps of
 * the largest unit that still gives FEW_STOPS stops. Every stop is a whole number
 * of the stored unit (base ms).
 */
export function snapPoints(ladder: number[], lo: number, hi: number, base = 1): number[] {
  if (!(hi > lo)) return [lo];
  const inRange = ladder.filter((s) => s > lo && s < hi && s % base === 0);
  let pts = [lo, ...inRange, hi];
  if (pts.length < FEW_STOPS) {
    const units = LARGEST_FIRST.filter((u) => u !== "ms" && UNIT_MS[u] >= base);
    const u = UNIT_MS[units.find((x) => (hi - lo) / UNIT_MS[x] >= FEW_STOPS - 1) ?? units.at(-1)!];
    pts = [lo];
    for (let v = Math.ceil(lo / u) * u; v < hi; v += u) if (v > lo) pts.push(v);
    pts.push(hi);
  }
  return [...new Set(pts)].sort((a, b) => a - b);
}

/** The stop nearest to ms, measured on a log scale (40 s sits nearer 30 s than 1 min). */
export function nearestStop(pts: number[], ms: number): number {
  let best = 0;
  const d = (p: number) => Math.abs(Math.log1p(p) - Math.log1p(Math.max(0, ms)));
  for (let i = 1; i < pts.length; i++) if (d(pts[i]!) < d(pts[best]!)) best = i;
  return best;
}
