// Five-field cron (minute hour day-of-month month day-of-week), parsed,
// described in English and stepped forward to the next runs. Times are UTC.
//
// Grammar and the day rule follow crontab(5) (Vixie cron, as in cronie and
// most schedulers): lists, ranges, steps ("*/15", "1-5/2", "10/5" = 10-max/5),
// month and weekday names, 7 = Sunday, the @hourly… macros, and when both day
// fields are restricted a day matches either one. Wording follows cRonstrue
// (github.com/bradymholt/cRonstrue). A few dozen lines instead of a dependency:
// cron-parser and cRonstrue together are ~60 kB for features (seconds field,
// L/W/#, locales) the schedules here don't take.

export interface Cron {
  minute: Set<number>;
  hour: Set<number>;
  dom: Set<number>;
  month: Set<number>;
  dow: Set<number>;
  /** The raw five fields after macro expansion. */
  fields: string[];
}

const MACROS: Record<string, string> = {
  "@yearly": "0 0 1 1 *",
  "@annually": "0 0 1 1 *",
  "@monthly": "0 0 1 * *",
  "@weekly": "0 0 * * 0",
  "@daily": "0 0 * * *",
  "@midnight": "0 0 * * *",
  "@hourly": "0 * * * *",
};

const MONTHS = ["jan", "feb", "mar", "apr", "may", "jun", "jul", "aug", "sep", "oct", "nov", "dec"];
const DAYS = ["sun", "mon", "tue", "wed", "thu", "fri", "sat"];
const SPECS = [
  { name: "minute", min: 0, max: 59 },
  { name: "hour", min: 0, max: 23 },
  { name: "day of month", min: 1, max: 31 },
  { name: "month", min: 1, max: 12, names: MONTHS, base: 1 },
  { name: "day of week", min: 0, max: 7, names: DAYS, base: 0 },
] as const;

type Spec = (typeof SPECS)[number];

function num(t: string, f: Spec): number | null {
  if (/^\d+$/.test(t)) return Number(t);
  if ("names" in f) {
    const i = (f.names as readonly string[]).indexOf(t.toLowerCase());
    if (i >= 0) return i + f.base;
  }
  return null;
}

function parseField(text: string, f: Spec): Set<number> | string {
  const fmin: number = f.min;
  const fmax: number = f.max;
  const out = new Set<number>();
  for (const part of text.split(",")) {
    const m = /^(\*|\w+)(?:-(\w+))?(?:\/(\d+))?$/.exec(part);
    if (!m) return `Can't read “${part}” in the ${f.name} field`;
    const step = m[3] === undefined ? 1 : Number(m[3]);
    if (step < 1) return `Steps must be at least 1 (${f.name})`;
    let lo = fmin;
    let hi = fmax;
    if (m[1] !== "*") {
      const a = num(m[1]!, f);
      if (a === null) return `Can't read “${m[1]}” in the ${f.name} field`;
      lo = a;
      hi = m[2] !== undefined ? (num(m[2], f) ?? NaN) : m[3] !== undefined ? fmax : a;
      if (Number.isNaN(hi)) return `Can't read “${m[2]}” in the ${f.name} field`;
    } else if (m[2] !== undefined) return `Can't read “${part}” in the ${f.name} field`;
    if (lo < fmin || hi > fmax) return `The ${f.name} goes from ${fmin} to ${f.name === "day of week" ? 6 : fmax}`;
    if (lo > hi) return `“${part}” runs backwards (${f.name})`;
    for (let v = lo; v <= hi; v += step) out.add(f.name === "day of week" && v === 7 ? 0 : v);
  }
  return out;
}

/** Parses a cron expression, or says what is wrong with it. */
export function parseCron(expr: string): Cron | { error: string } {
  const t = expr.trim().replace(/\s+/g, " ");
  if (!t) return { error: "Empty schedule" };
  const fields = (MACROS[t.toLowerCase()] ?? t).split(" ");
  if (t.startsWith("@") && !MACROS[t.toLowerCase()]) return { error: `Unknown shortcut ${t}; use @hourly, @daily, @weekly, @monthly or @yearly` };
  if (fields.length !== 5) return { error: `A schedule has 5 fields (minute hour day month weekday); this has ${fields.length}` };
  const sets: Set<number>[] = [];
  for (let i = 0; i < 5; i++) {
    const r = parseField(fields[i]!, SPECS[i]!);
    if (typeof r === "string") return { error: r };
    sets.push(r);
  }
  const [minute, hour, dom, month, dow] = sets as [Set<number>, Set<number>, Set<number>, Set<number>, Set<number>];
  return { minute, hour, dom, month, dow, fields };
}

function dayMatches(c: Cron, d: Date): boolean {
  const a = c.dom.has(d.getUTCDate());
  const b = c.dow.has(d.getUTCDay());
  // crontab(5): if either day field starts with "*", both must match; otherwise either may.
  return c.fields[2]!.startsWith("*") || c.fields[4]!.startsWith("*") ? a && b : a || b;
}

/** The next `count` run times strictly after `from` (UTC). Looks at most 5 years ahead. */
export function nextRuns(c: Cron, from: Date, count: number): Date[] {
  const out: Date[] = [];
  const t = new Date(from.getTime());
  t.setUTCSeconds(0, 0);
  t.setUTCMinutes(t.getUTCMinutes() + 1);
  const end = from.getTime() + 5 * 366 * 86_400_000;
  while (out.length < count && t.getTime() <= end) {
    if (!c.month.has(t.getUTCMonth() + 1)) {
      t.setUTCMonth(t.getUTCMonth() + 1, 1);
      t.setUTCHours(0, 0);
    } else if (!dayMatches(c, t)) {
      t.setUTCDate(t.getUTCDate() + 1);
      t.setUTCHours(0, 0);
    } else if (!c.hour.has(t.getUTCHours())) {
      t.setUTCHours(t.getUTCHours() + 1, 0);
    } else if (!c.minute.has(t.getUTCMinutes())) {
      t.setUTCMinutes(t.getUTCMinutes() + 1);
    } else {
      out.push(new Date(t.getTime()));
      t.setUTCMinutes(t.getUTCMinutes() + 1);
    }
  }
  return out;
}

const DAY_NAMES = ["Sunday", "Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday"];
const MONTH_NAMES = ["January", "February", "March", "April", "May", "June", "July", "August", "September", "October", "November", "December"];
const pad = (n: number) => String(n).padStart(2, "0");
const sorted = (s: Set<number>) => [...s].sort((a, b) => a - b);
const and = (l: string[]) => (l.length < 2 ? (l[0] ?? "") : `${l.slice(0, -1).join(", ")} and ${l.at(-1)}`);
const ordinal = (n: number) => `${n}${n % 10 === 1 && n !== 11 ? "st" : n % 10 === 2 && n !== 12 ? "nd" : n % 10 === 3 && n !== 13 ? "rd" : "th"}`;
const everyN = (f: string) => /^\*\/(\d+)$/.exec(f)?.[1];

/** A short English description, like "Every day at 03:00 UTC". */
export function describeCron(c: Cron): string {
  const [fm, fh, fd, fM, fw] = c.fields as [string, string, string, string, string];
  const mins = sorted(c.minute);
  const hours = sorted(c.hour);

  let time: string;
  if (fm === "*" && fh === "*") time = "Every minute";
  else if (everyN(fm) && fh === "*") time = `Every ${everyN(fm)} minutes`;
  else if (mins.length === 1 && fh === "*") time = mins[0] === 0 ? "Every hour" : `Every hour at minute ${mins[0]}`;
  else if (mins.length === 1 && everyN(fh)) time = `Every ${everyN(fh)} hours${mins[0] ? ` at minute ${mins[0]}` : ""}`;
  else if (mins.length === 1 && hours.length <= 4) time = `At ${and(hours.map((h) => `${pad(h)}:${pad(mins[0]!)}`))} UTC`;
  else
    time = `At ${fm === "*" ? "every minute" : `minute ${and(mins.map(String))}`}${fh === "*" ? "" : ` past ${hours.length > 6 ? `${hours.length} hours` : `hour ${and(hours.map(String))}`}`}`;
  const fixedTime = time.endsWith("UTC");

  const days: string[] = [];
  if (fw !== "*") {
    const w = sorted(c.dow);
    days.push(
      w.join() === "1,2,3,4,5"
        ? "on weekdays"
        : w.join() === "0,6"
          ? "on weekends"
          : `on ${and(w.map((d) => (w.length > 2 ? DAY_NAMES[d]!.slice(0, 3) : DAY_NAMES[d]!)))}`,
    );
  }
  if (fd !== "*") {
    const d = sorted(c.dom);
    const s = `on the ${and(d.map(ordinal))}`;
    days.push(fw !== "*" ? `or ${s}` : s);
  }
  const month = fM === "*" ? "" : ` in ${and(sorted(c.month).map((m) => MONTH_NAMES[m - 1]!.slice(0, fM.includes(",") || fM.includes("-") ? 3 : undefined)))}`;
  const at = time.replace(/^At/, "at");
  if (fixedTime && !month && fd === "*" && fw === "*") return `Every day ${at}`;
  if (fixedTime && !month && fd === "*") return `Every ${days[0]!.slice(3).replace(/^weekdays$/, "weekday").replace(/^weekends$/, "weekend day")} ${at}`;
  if (fixedTime && !month && fw === "*") return `Every month ${days[0]} ${at}`;
  return `${time}${days.length ? ` ${days.join(" ")}` : ""}${month}`;
}

/** Description of a schedule string, or the parse error. */
export function explainCron(expr: string): { ok: true; text: string; cron: Cron } | { ok: false; text: string } {
  const c = parseCron(expr);
  return "error" in c ? { ok: false, text: c.error } : { ok: true, text: describeCron(c), cron: c };
}
