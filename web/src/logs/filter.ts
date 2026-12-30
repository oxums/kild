// Pure log filtering: level detection, search (plain or regex), time ranges,
// and the URL form of a filter. The server applies the same rules
// (core/api/logs.go); both test against core/api/testdata/log-levels.json.
import type { LogEntry } from "@/live/logs";

export type Level = "error" | "warn" | "info" | "debug";
export const LEVELS: readonly Level[] = ["error", "warn", "info", "debug"];

// ---------------------------------------------------------------- levels

const reJSON = /"(?:level|lvl|severity|log\.level)"\s*:\s*(?:"([A-Za-z]+)"|(\d+))/;
const reLogfmt = /(?:^|\s)(?:level|lvl|severity)=["']?([A-Za-z]+)/;
const reExcept = /^\s*(?:panic:|Traceback \(most recent call last\)|\w*(?:Error|Exception):)/;
const reUpper = /\b(FATAL|PANIC|CRITICAL|CRIT|EMERG|ALERT|SEVERE|ERROR|ERR|WARNING|WARN|INFO|NOTICE|DEBUG|TRACE|VERBOSE|DBG)\b/;
const reDelimit = /(?:^|[\s[(<|])(fatal|panic|error|err|warning|warn|info|notice|debug|trace)(?:[\]):>|]|:\s|:$)/i;

export function normLevel(w: string): Level | "" {
  switch (w.toLowerCase()) {
    case "fatal": case "panic": case "critical": case "crit": case "emerg": case "emergency": case "alert": case "severe": case "error": case "err": case "e":
      return "error";
    case "warn": case "warning": case "w":
      return "warn";
    case "info": case "information": case "informational": case "notice": case "i":
      return "info";
    case "debug": case "trace": case "verbose": case "dbg": case "d": case "t":
      return "debug";
  }
  return "";
}

/** A line's level: JSON/logfmt level field, exception, level word, else stderr → stderrLevel, else info. */
export function detectLevel(stream: string, text: string, stderrLevel: string = "error"): Level {
  let m = reJSON.exec(text);
  if (m) {
    if (m[1]) {
      const l = normLevel(m[1]);
      if (l) return l;
    } else {
      let n = Number(m[2]); // pino and bunyan count from 10 to 60
      if (n >= 100) n = n / 10 + 10; // Monolog: 100 debug, 200 info, 250 notice, 300 warning, 400 error and up
      return n >= 50 ? "error" : n >= 40 ? "warn" : n >= 30 ? "info" : "debug";
    }
  }
  m = reLogfmt.exec(text);
  if (m) {
    const l = normLevel(m[1] ?? "");
    if (l) return l;
  }
  if (reExcept.test(text)) return "error";
  m = reUpper.exec(text) ?? reDelimit.exec(text);
  if (m) return normLevel(m[1] ?? "") || "info";
  if (stream === "stderr") return normLevel(stderrLevel) || "error";
  return "info";
}

// Lines are immutable once received, so each is classified once (per stderr setting).
const levelCaches = new Map<string, WeakMap<LogEntry, Level>>();
export function levelOf(l: LogEntry, stderrLevel: string): Level {
  let cache = levelCaches.get(stderrLevel);
  if (!cache) levelCaches.set(stderrLevel, (cache = new WeakMap()));
  let v = cache.get(l);
  if (!v) cache.set(l, (v = detectLevel(l.stream, l.text, stderrLevel)));
  return v;
}

// ---------------------------------------------------------------- search

export interface Query {
  re: RegExp | null;
  /** Shown inline when the pattern does not compile. */
  error?: string;
}

/** Compiles a search; never throws. Empty text: no search. */
export function compileQuery(q: string, regex: boolean, caseSensitive: boolean): Query {
  if (!q) return { re: null };
  const src = regex ? q : q.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
  try {
    return { re: new RegExp(src, caseSensitive ? "g" : "gi") };
  } catch (e) {
    return { re: null, error: (e as Error).message.replace(/^Invalid regular expression: /, "") };
  }
}

/** [start, end) of each match in text, at most max; empty matches are skipped. */
export function matchRanges(text: string, re: RegExp, max = Infinity): [number, number][] {
  const out: [number, number][] = [];
  re.lastIndex = 0;
  let m: RegExpExecArray | null;
  while (out.length < max && (m = re.exec(text))) {
    if (m[0] === "") {
      re.lastIndex++;
      continue;
    }
    out.push([m.index, m.index + m[0].length]);
  }
  return out;
}

export function testLine(re: RegExp, text: string): boolean {
  re.lastIndex = 0;
  return re.test(text);
}

// ---------------------------------------------------------------- time

/** "15m" → ms. Units s, m, h, d. NaN when it does not parse. */
export function parseDuration(s: string): number {
  const m = /^\s*(\d+(?:\.\d+)?)\s*([smhd])\s*$/i.exec(s);
  if (!m) return NaN;
  return Number(m[1]) * { s: 1e3, m: 6e4, h: 36e5, d: 864e5 }[m[2]!.toLowerCase() as "s"];
}

/**
 * The time filter: a preset ("15m", "deployment") or a custom range (ms
 * since the epoch; either end open). Relative presets move with now.
 */
export type TimeFilter = { kind: "preset"; preset: string } | { kind: "range"; from?: number; until?: number };

export function resolveTime(t: TimeFilter | undefined, now: number, deploymentStart?: number): { from?: number; until?: number } {
  if (!t) return {};
  if (t.kind === "range") return { from: t.from, until: t.until };
  if (t.preset === "deployment") return { from: deploymentStart };
  const d = parseDuration(t.preset);
  return Number.isFinite(d) ? { from: now - d } : {};
}

const UNIT = { s: "second", m: "minute", h: "hour", d: "day" };

/** "15m" → "Last 15 minutes", "1h" → "Last hour". */
export function presetLabel(preset: string): string {
  if (preset === "deployment") return "This deployment";
  const n = parseFloat(preset);
  const unit = UNIT[preset.trim().slice(-1).toLowerCase() as "s"];
  return n === 1 ? `Last ${unit}` : `Last ${n} ${unit}s`;
}

/** "14:02:07" today, "Dec 29, 14:02:07" otherwise. */
export function timeText(ms: number, now = Date.now()): string {
  const d = new Date(ms);
  const day = d.toDateString() !== new Date(now).toDateString();
  return d.toLocaleString(undefined, { ...(day && { month: "short", day: "numeric" }), hour: "2-digit", minute: "2-digit", second: "2-digit" });
}

/** "2026-12-30 14:02:07" on this browser's clock: what a time field shows to edit. */
export function editableTime(ms?: number): string {
  if (ms === undefined) return "";
  return new Date(ms - new Date(ms).getTimezoneOffset() * 60_000).toISOString().slice(0, 19).replace("T", " ");
}

/**
 * A time somebody typed or pasted: "14:30", "yesterday 9:05", "10m ago", "2026-12-30 14:30",
 * a log line's own timestamp. A clock time is the last one that was, never one to come.
 * undefined: left open. null: not a time. end: it closes a range, so a day alone counts whole.
 */
export function parseWhen(text: string, now: number, end = false): number | undefined | null {
  const s = text.trim().toLowerCase();
  if (!s || (end && s === "now")) return undefined;
  if (s === "now") return now;
  const back = parseDuration(s.replace(/^-|\s*ago$/g, ""));
  if (Number.isFinite(back)) return now - back;
  const clock = /^(?:(today|yesterday)\s+)?(\d{1,2}):(\d{2})(?::(\d{2}))?$/.exec(s);
  if (clock) {
    const [h, m, sec] = [clock[2], clock[3], clock[4] ?? 0].map(Number) as [number, number, number];
    if (h > 23 || m > 59 || sec > 59) return null;
    const d = new Date(now);
    d.setHours(h, m, sec, 0);
    if (clock[1] === "yesterday" || (!clock[1] && d.getTime() > now)) d.setDate(d.getDate() - 1);
    return d.getTime();
  }
  const date = /^(\d{4}-\d{2}-\d{2})(?:[t\s]+(\d{1,2}:\d{2}(?::\d{2}(?:[.,]\d+)?)?)\s*(z|[+-]\d{2}:?\d{2})?)?$/.exec(s);
  if (!date) return null;
  const zone = (date[3] ?? "").toUpperCase().replace(/^([+-]\d{2})(\d{2})$/, "$1:$2");
  const time = (date[2] ?? "00:00").replace(/^(\d):/, "0$1:").replace(",", ".");
  const d = new Date(`${date[1]}T${time}${zone}`);
  if (end && !date[2]) d.setDate(d.getDate() + 1);
  return Number.isNaN(d.getTime()) ? null : d.getTime();
}

export function inRange(timeMs: number, r: { from?: number; until?: number }): boolean {
  return (r.from === undefined || timeMs >= r.from) && (r.until === undefined || timeMs < r.until);
}

// ---------------------------------------------------------------- filter state

export interface LogFilter {
  q: string;
  regex: boolean;
  caseSensitive: boolean;
  /** Show only matching lines; off highlights matches in place. */
  only: boolean;
  /** Empty: every level. */
  levels: Level[];
  time?: TimeFilter;
}

export const EMPTY_FILTER: LogFilter = { q: "", regex: false, caseSensitive: false, only: false, levels: [] };

export function isActive(f: LogFilter): boolean {
  return !!f.q || f.levels.length > 0 || !!f.time;
}

/** Compact URL form: q, re, cs, only, lv, t (preset or from~until). */
export function encodeFilter(f: LogFilter): string {
  const p = new URLSearchParams();
  if (f.q) p.set("q", f.q);
  if (f.regex) p.set("re", "1");
  if (f.caseSensitive) p.set("cs", "1");
  if (f.only) p.set("only", "1");
  if (f.levels.length) p.set("lv", f.levels.join(","));
  if (f.time) p.set("t", f.time.kind === "preset" ? f.time.preset : `${f.time.from ?? ""}~${f.time.until ?? ""}`);
  return p.toString();
}

export function decodeFilter(s: string | undefined): LogFilter {
  if (!s) return EMPTY_FILTER;
  const p = new URLSearchParams(s);
  const t = p.get("t");
  let time: TimeFilter | undefined;
  if (t?.includes("~")) {
    const [a, b] = t.split("~").map((x) => (x ? Number(x) : undefined));
    if (Number.isFinite(a ?? 0) && Number.isFinite(b ?? 0)) time = { kind: "range", from: a, until: b };
  } else if (t && (t === "deployment" || Number.isFinite(parseDuration(t)))) time = { kind: "preset", preset: t };
  return {
    q: p.get("q") ?? "",
    regex: p.get("re") === "1",
    caseSensitive: p.get("cs") === "1",
    only: p.get("only") === "1",
    levels: (p.get("lv") ?? "").split(",").filter((l): l is Level => (LEVELS as string[]).includes(l)),
    time,
  };
}

// ---------------------------------------------------------------- apply

export interface Applied {
  /** Lines to show, oldest first. */
  lines: LogEntry[];
  /** Per shown line: its search matches (empty when none). */
  ranges: [number, number][][];
  /** Every search match, in order: [index in lines, match number within the line]. */
  matches: [number, number][];
  /** True when counting stopped at the cap. */
  capped: boolean;
  /** Lines per level, after the time filter but before the level and search filters (chip counts). */
  counts: Record<Level, number>;
}

/**
 * Applies the filter. Level and time always remove lines; the search removes
 * them only with `only`, else it marks matches in place.
 */
export function applyFilter(
  all: readonly LogEntry[],
  f: LogFilter,
  q: Query,
  opts: { now: number; deploymentStart?: number; stderrLevel: string; maxMatches: number },
): Applied {
  const range = resolveTime(f.time, opts.now, opts.deploymentStart);
  const lv = f.levels.length ? new Set(f.levels) : null;
  const counts: Record<Level, number> = { error: 0, warn: 0, info: 0, debug: 0 };
  const lines: LogEntry[] = [];
  const ranges: [number, number][][] = [];
  const matches: [number, number][] = [];
  let capped = false;
  for (const l of all) {
    if (!inRange(l.timeMs, range)) continue;
    const level = levelOf(l, opts.stderrLevel);
    counts[level]++;
    if (lv && !lv.has(level)) continue;
    let r: [number, number][] = [];
    if (q.re) {
      const left = opts.maxMatches - matches.length;
      if (left > 0) r = matchRanges(l.text, q.re, left);
      else {
        capped = true;
        if (f.only && !testLine(q.re, l.text)) continue;
      }
      if (f.only && !r.length && left > 0) continue;
    }
    const i = lines.length;
    lines.push(l);
    ranges.push(r);
    for (let k = 0; k < r.length; k++) matches.push([i, k]);
  }
  return { lines, ranges, matches, capped, counts };
}

/** The visible lines as plain text: "time stream text" per line. */
export function linesToText(lines: readonly LogEntry[]): string {
  return lines.map((l) => `${new Date(l.timeMs).toISOString()} ${l.stream.padEnd(6)} ${l.text}`).join("\n") + (lines.length ? "\n" : "");
}
