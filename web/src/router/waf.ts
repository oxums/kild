// The web application firewall's pure helpers (D217): reading its matches out
// of HTTP log lines, the exclusion scopes "Add exclusion…" offers, and the
// words the WAF tab shows for each paranoia level.
import type { WafPolicy, WafView } from "./wafApi";

/** A firewall match read from an HTTP access line (core/telemetry accessLine). */
export interface WafHit {
  ids: number[];
  /** true: detect-only, the request went through ("would have blocked"). */
  detect: boolean;
  method: string;
  host: string;
  /** The path without its query. */
  path: string;
  status: number;
}

// "GET shop.example.com/search?q=x 403 2ms 0 B waf:942100,942190"
const LINE = /^(\S+) ([^\s/]*)(\/\S*) (\d{3}) .* (waf(?:-detect)?):(\d+(?:,\d+)*)$/;

export function parseWafLine(text: string): WafHit | null {
  const m = LINE.exec(text);
  if (!m) return null;
  return {
    method: m[1]!,
    host: m[2]!,
    path: m[3]!.split("?")[0]!,
    status: Number(m[4]),
    detect: m[5] === "waf-detect",
    ids: m[6]!.split(",").map(Number),
  };
}

/** The log search that finds firewall matches (blocked and detect-only). */
export const WAF_LOG_QUERY = "waf(-detect)?:\\d";

export type WafScope = "path" | "prefix" | "all";

/** The exclusion path for a scope: this path, everything under its folder, or every path. */
export function scopePath(path: string, scope: WafScope): string {
  if (scope === "all") return "";
  if (scope === "path") return path;
  const dir = path.endsWith("/") ? path : path.slice(0, path.lastIndexOf("/") + 1);
  return dir === "/" ? "" : dir + "*";
}

/** A short label for an exclusion's path. */
export const pathLabel = (p?: string) => (!p || p === "*" || p === "/*" ? "every path" : p);

export const PARANOIA: Record<number, string> = {
  1: "Baseline: hardly ever a false alarm.",
  2: "More attacks caught; expect a few false alarms.",
  3: "Banking grade: false alarms expected, plan exclusions.",
  4: "Everything: many false alarms, at your own risk.",
};

/** What runs with this policy (core/waf Effective): its own fields, the settings where it says nothing. */
export function effectiveWaf(v: Pick<WafView, "flag" | "inherited" | "inheritedOn">, p: WafPolicy = {}) {
  return {
    on: v.flag && (p.enabled ?? v.inheritedOn),
    mode: p.mode || v.inherited.mode,
    paranoia: p.paranoia || v.inherited.paranoia,
    threshold: p.threshold || v.inherited.threshold,
  };
}

export interface WafCounts {
  blocked: number;
  detected: number;
  /** Rules by matches, most first, with the latest path each matched on. */
  rules: { id: number; n: number; path: string; detect: boolean }[];
}

/** Counts firewall matches in log lines (the tab's "last N days"). */
export function countHits(texts: string[]): WafCounts {
  let blocked = 0;
  let detected = 0;
  const by = new Map<number, WafCounts["rules"][number]>();
  // Lines come oldest first (resource-logs), so the last path seen per rule is its latest.
  for (const t of texts) {
    const h = parseWafLine(t);
    if (!h) continue;
    if (h.detect) detected++;
    else blocked++;
    for (const id of h.ids) {
      const r = by.get(id);
      if (r) Object.assign(r, { n: r.n + 1, path: h.path, detect: h.detect });
      else by.set(id, { id, n: 1, path: h.path, detect: h.detect });
    }
  }
  return { blocked, detected, rules: [...by.values()].sort((a, b) => b.n - a.n || a.id - b.id) };
}

/** Rule-id input: "942100, 942190 941100" → ids, or the words that are not ids. */
export function parseIds(s: string): { ids: number[]; bad: string[] } {
  const parts = s.split(/[\s,]+/).filter(Boolean);
  const bad = parts.filter((p) => !/^\d{6}$/.test(p));
  return { ids: [...new Set(parts.filter((p) => /^\d{6}$/.test(p)).map(Number))], bad };
}
