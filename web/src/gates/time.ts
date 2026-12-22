// Wall-clock times in a chosen IANA zone ↔ instants. A scheduled change or a
// one-off freeze is picked as "22:00 in Europe/Rome", not in the browser's zone.

const fmt = new Map<string, Intl.DateTimeFormat>();
interface Parts {
  year: number;
  month: number;
  day: number;
  hour: number;
  minute: number;
  second: number;
}

function parts(t: number, tz: string): Parts {
  let f = fmt.get(tz);
  if (!f) {
    f = new Intl.DateTimeFormat("en-US", {
      timeZone: tz,
      hourCycle: "h23",
      year: "numeric",
      month: "2-digit",
      day: "2-digit",
      hour: "2-digit",
      minute: "2-digit",
      second: "2-digit",
    });
    fmt.set(tz, f);
  }
  const o: Record<string, number> = Object.fromEntries(
    f.formatToParts(t).map((p) => [p.type, Number(p.value)]),
  );
  return {
    year: o.year ?? 0,
    month: o.month ?? 1,
    day: o.day ?? 1,
    hour: o.hour ?? 0,
    minute: o.minute ?? 0,
    second: o.second ?? 0,
  };
}

/** How far tz is ahead of UTC at instant t, in ms. */
export function offset(t: number, tz: string): number {
  const p = parts(t, tz);
  return (
    Date.UTC(p.year, p.month - 1, p.day, p.hour, p.minute, p.second) -
    Math.floor(t / 1000) * 1000
  );
}

/** "2026-12-19T22:00" read in tz → the instant. Invalid input or zone: null. */
export function fromZoned(local: string, tz: string): Date | null {
  const m = /^(\d{4})-(\d{2})-(\d{2})T(\d{2}):(\d{2})$/.exec(local);
  if (!m) return null;
  try {
    const [y, mo, d, h, mi] = m.slice(1).map(Number) as [
      number,
      number,
      number,
      number,
      number,
    ];
    const wall = Date.UTC(y, mo - 1, d, h, mi);
    // Two passes: the offset at the guess can differ from the offset at the answer across a DST change.
    const t = wall - offset(wall - offset(wall, tz), tz);
    return new Date(t);
  } catch {
    return null;
  }
}

/** The instant as "YYYY-MM-DDTHH:mm" on tz's wall clock, for <input type="datetime-local">. */
export function toZoned(t: Date | number | string, tz: string): string {
  try {
    const p = parts(new Date(t).getTime(), tz);
    const two = (n: number) => String(n).padStart(2, "0");
    return `${p.year}-${two(p.month)}-${two(p.day)}T${two(p.hour)}:${two(p.minute)}`;
  } catch {
    return "";
  }
}

/** The browser's zone, else UTC. */
export const localZone = (): string =>
  Intl.DateTimeFormat().resolvedOptions().timeZone || "UTC";

/** "Fri 19 Dec, 22:00" in tz (and the zone when it differs from the browser's). */
export function when(t: string | number | Date, tz?: string): string {
  const zone = tz || "UTC";
  try {
    const s = new Intl.DateTimeFormat(undefined, {
      timeZone: zone,
      weekday: "short",
      day: "numeric",
      month: "short",
      hour: "2-digit",
      minute: "2-digit",
    }).format(new Date(t));
    return zone === localZone() ? s : `${s} ${zone}`;
  } catch {
    return new Date(t).toLocaleString();
  }
}
