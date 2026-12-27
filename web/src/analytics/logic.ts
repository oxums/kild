// Pure helpers for the Analytics tab: tile changes, chart data, rule edits
// and the explorer queries behind "Show these requests". Kept apart from the
// components so they are tested without a DOM (logic.test.ts).
import type uPlot from "uplot";
import type { AnalyticsConfig, AnalyticsPoint } from "@/gen/api/types.gen";
import type { AnalyticsRule, RuleKind } from "./api";

/** The relative change from before to now; null when there is nothing to compare with. */
export function change(now: number, before: number): number | null {
  if (!before) return null;
  return (now - before) / before;
}

const compact = new Intl.NumberFormat(undefined, { notation: "compact", maximumFractionDigits: 1 });
/** 1234 → "1.2K": tiles and table counts. */
export const count = (n: number) => (n < 1000 ? String(Math.round(n)) : compact.format(n));
/** 0.0423 → "4.2%"; tiny but non-zero shares keep one visible digit. */
export function percent(share: number): string {
  if (share > 0 && share < 0.001) return "<0.1%";
  return `${(share * 100).toFixed(share < 0.1 ? 1 : 0)}%`;
}

/** [times in ms, visitors, requests, (filtered)] for TimeChart. */
export function chartData(points: AnalyticsPoint[] | null, withFiltered: boolean): uPlot.AlignedData {
  const p = points ?? [];
  const t = p.map((x) => Date.parse(x.t));
  const cols: number[][] = [t, p.map((x) => x.visitors), p.map((x) => x.requests)];
  if (withFiltered) cols.push(p.map((x) => x.filtered));
  return cols as uPlot.AlignedData;
}

/** Mirrors core/analytics.Guess: what a typed value most likely is. */
export function guess(raw: string): AnalyticsRule {
  const v = raw.trim();
  if (v.includes("/") && isPrefix(v)) return { kind: "cidr", value: v };
  if (isAddr(v)) return { kind: "ip", value: v };
  if (/^as\d+$/i.test(v) && Number(v.slice(2)) < 2 ** 32) return { kind: "asn", value: v.slice(2) };
  if (v.length > 2 && v.startsWith("/") && v.endsWith("/")) return { kind: "ua-regex", value: v.slice(1, -1) };
  return { kind: "ua", value: v };
}

const v4 = /^(25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)(\.(25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)){3}$/;
/** IPv4 dotted quad, or IPv6 in any of its spellings (zones refused, as netip does for prefixes). */
export function isAddr(v: string): boolean {
  return v4.test(v) || expand6(v) !== null;
}
export function isPrefix(v: string): boolean {
  const [a, b, extra] = v.split("/");
  if (extra !== undefined || !a || !b || !/^\d{1,3}$/.test(b)) return false;
  const bits = Number(b);
  return v4.test(a) ? bits <= 32 : expand6(a) !== null && bits <= 128;
}

/** The eight 16-bit groups of an IPv6 address, or null. */
export function expand6(v: string): number[] | null {
  if (!v.includes(":") || v.includes("%")) return null;
  let s = v;
  let tail: number[] = [];
  const last = s.slice(s.lastIndexOf(":") + 1);
  if (last.includes(".")) {
    if (!v4.test(last)) return null;
    const q = last.split(".").map(Number);
    tail = [(q[0]! << 8) | q[1]!, (q[2]! << 8) | q[3]!];
    s = s.slice(0, s.length - last.length) + "0:0"; // two groups, replaced by the address below
  }
  const parts = s.split("::");
  if (parts.length > 2) return null;
  const read = (x: string) => (x === "" ? [] : x.split(":"));
  const head = read(parts[0]!);
  const rest = parts.length === 2 ? read(parts[1]!) : [];
  if ([...head, ...rest].some((g) => !/^[0-9a-f]{1,4}$/i.test(g))) return null;
  const known = head.length + rest.length;
  if (parts.length === 1 ? known !== 8 : known > 7) return null;
  let groups = [...head, ...Array(8 - known).fill("0"), ...rest].map((g) => parseInt(g, 16));
  if (tail.length) groups = [...groups.slice(0, 6), ...tail];
  return groups;
}

/** The network an address sits in: /24 for IPv4, /64 for IPv6 (one home or office). */
export function networkOf(addr: string): string | null {
  if (v4.test(addr)) return addr.split(".").slice(0, 3).join(".") + ".0/24";
  const g = expand6(addr);
  if (!g) return null;
  return g.slice(0, 4).map((x) => x.toString(16)).join(":") + "::/64";
}

const sameRule = (a: AnalyticsRule, b: AnalyticsRule) => a.kind === b.kind && a.value.toLowerCase() === b.value.toLowerCase();

/** Adds a rule to a list unless an equal one is there (user agents compare without case, as matching does). */
export function addRule(list: AnalyticsRule[] | null | undefined, r: AnalyticsRule): AnalyticsRule[] {
  const l = list ?? [];
  return l.some((x) => sameRule(x, r)) ? l : [...l, r];
}
export const removeRule = (list: AnalyticsRule[] | null | undefined, r: AnalyticsRule) => (list ?? []).filter((x) => !sameRule(x, r));
export const hasRule = (list: AnalyticsRule[] | null | undefined, r: AnalyticsRule) => (list ?? []).some((x) => sameRule(x, r));

/** The presets in effect: the service's own list, else the defaults (null presets means "follow the defaults"). */
export function presetIds(c: AnalyticsConfig, defaults: string[] | null): string[] {
  return c.presets ? c.presets.map((p) => p.id) : (defaults ?? []);
}

/** Turns a preset on or off; the first edit copies the defaults into the service's own list, pinned at today's versions. */
export function togglePreset(c: AnalyticsConfig, defaults: string[] | null, versions: Record<string, string>, id: string, on: boolean): AnalyticsConfig {
  const own = c.presets ?? (defaults ?? []).map((d) => ({ id: d, version: versions[d] }));
  const next = on ? (own.some((p) => p.id === id) ? own : [...own, { id, version: versions[id] }]) : own.filter((p) => p.id !== id);
  return { ...c, presets: next };
}

/** Moves every preset to today's version (after the user reviewed the change). */
export function updatePresets(c: AnalyticsConfig, versions: Record<string, string>): AnalyticsConfig {
  if (!c.presets) return c;
  return { ...c, presets: c.presets.map((p) => ({ ...p, version: versions[p.id] ?? p.version })) };
}

/** A canonical form for "is the draft different from what is saved". */
export function configKey(c: AnalyticsConfig | null | undefined): string {
  const x = c ?? {};
  const rules = (l?: AnalyticsRule[] | null) => (l ?? []).map((r) => [r.kind, r.value, r.note ?? ""]);
  return JSON.stringify([x.count || "all-except-excluded", !!x.off, rules(x.exclude), rules(x.alwaysCount), x.presets?.map((p) => [p.id, p.version ?? ""]) ?? null]);
}

export const KIND_LABEL: Record<RuleKind, string> = {
  ua: "User agent contains",
  "ua-exact": "User agent is",
  "ua-regex": "User agent matches",
  ip: "Address",
  cidr: "Range",
  asn: "Network (ASN)",
};

/** Problems the editor can see before the server does (the server checks everything again at stage). */
export function ruleProblem(r: AnalyticsRule, maxBytes: number): string | null {
  const v = r.value.trim();
  if (!v) return "Empty: type a value or remove the row.";
  if (new TextEncoder().encode(v).length > maxBytes) return `Longer than ${maxBytes} bytes (analytics.filters.max_rule_bytes).`;
  switch (r.kind) {
    case "ip":
      return isAddr(v) ? null : "Not an IP address: write it like 203.0.113.9 or 2001:db8::1.";
    case "cidr":
      return isPrefix(v) ? null : "Not a range: write it like 203.0.113.0/24 or 2001:db8::/32.";
    case "asn":
      return /^\d+$/.test(v) && Number(v) < 2 ** 32 ? null : "Not a network number: write the number only, like 15169.";
    case "ua-regex":
      try {
        RegExp(v); // throws on a pattern JavaScript cannot read; RE2 on the server is stricter still
        return null;
      } catch {
        return "Not a valid pattern: check the brackets and escapes.";
      }
  }
  return null;
}

const quote = (s: string) => `"${s.replace(/\\/g, "\\\\").replace(/"/g, '\\"')}"`;
/** This very text: a * alone would match anything. */
const exact = (s: string) => quote(s).replaceAll("*", "\\*");
const reEscape = (s: string) => s.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");

export type Dim = "path" | "referrer" | "country" | "status" | "ua";

/** The explorer query for "Show these requests": the service's raw requests with that one value, per minute. */
export function explorerQuery(serviceId: string, dim: Dim, key: string): string | null {
  let f: string;
  switch (dim) {
    case "path":
      if (key === "(other)") return null;
      f = `path=${exact(key)}`;
      break;
    case "country":
      if (key === "(other)") return null;
      f = `country=${exact(key === "(unknown)" ? "" : key)}`;
      break;
    case "status":
      if (!/^\d{3}$/.test(key)) return null;
      f = `http_status=${key}`;
      break;
    case "ua":
      if (key === "(other)") return null;
      f = `client_ua=${exact(key === "(none)" ? "" : key)}`;
      break;
    case "referrer":
      if (key === "(other)" || key === "(unknown)") return null;
      if (key === "(direct)") f = `referer=""`;
      else if (key === "(internal)") return null;
      else f = `referer=~${quote(key.includes("/") ? "^https?://" + reEscape(key) : "^https?://" + reEscape(key) + "([:/?#]|$)")}`;
      break;
  }
  return `http{service=${serviceId} ${f}} rollup count | rate`;
}

/** What "Exclude" adds for a row, if that row can be excluded at all. "Contains", not "is": the table
 * holds user agents cut to analytics.field.max_bytes, and a cut one still matches the whole header. */
export function excludeRule(dim: Dim, key: string): AnalyticsRule | null {
  if (dim !== "ua" || key === "(none)" || key === "(other)" || !key) return null;
  return { kind: "ua", value: key };
}
