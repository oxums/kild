// Pure monitor helpers: state ranking and labels, the one-line rule summary,
// duration fields ("5m" ⇄ seconds), editor drafts.
import { cronErrors } from "@/cronmon/logic";
import type { AlertStateName, Monitor, MonitorInput, MonitorKind } from "./types";

export const STATE_RANK: Record<AlertStateName, number> = { firing: 0, resolving: 1, pending: 2, ok: 3, paused: 4 };

export const STATE_LABEL: Record<AlertStateName, string> = { firing: "Firing", resolving: "Resolving", pending: "Pending", ok: "OK", paused: "Paused" };

/** Firing first, then resolving, pending, ok, paused; by name inside a state (the server's order). */
export function sortMonitors(list: Monitor[]): Monitor[] {
  return [...list].sort((a, b) => STATE_RANK[a.state?.state ?? "ok"] - STATE_RANK[b.state?.state ?? "ok"] || a.name.localeCompare(b.name));
}

export const stateOf = (m: Monitor): AlertStateName => (m.enabled === false ? "paused" : (m.state?.state ?? "ok"));

/** Silenced right now (the until is in the future). */
export const isSilenced = (m: Monitor, now = Date.now()) => !!m.state?.silencedUntil && Date.parse(m.state.silencedUntil) > now;
export const isAcked = (m: Monitor) => !!m.state?.ackAt;
export const canAck = (m: Monitor) => stateOf(m) === "firing" || stateOf(m) === "resolving";

/** Seconds → "30s", "5m", "1h30m", "2d". */
export function fmtSeconds(s: number | undefined): string {
  if (!s) return "";
  const parts: string[] = [];
  let r = Math.round(s);
  for (const [u, n] of [["d", 86400], ["h", 3600], ["m", 60], ["s", 1]] as const) {
    if (r >= n) {
      parts.push(`${Math.floor(r / n)}${u}`);
      r %= n;
    }
  }
  return parts.join("");
}

/** "5m", "1h30m", "90", "2d" → seconds; undefined when empty; NaN when unreadable. */
export function parseSeconds(v: string): number | undefined {
  const t = v.trim().toLowerCase();
  if (!t) return undefined;
  if (/^\d+$/.test(t)) return Number(t);
  const re = /(\d+(?:\.\d+)?)\s*(d|h|m|s)/g;
  let total = 0;
  let used = 0;
  for (const m of t.matchAll(re)) {
    total += Number(m[1]) * { d: 86400, h: 3600, m: 60, s: 1 }[m[2] as "d" | "h" | "m" | "s"];
    used += m[0].length;
  }
  return used === t.replace(/\s+/g, "").length && used ? Math.round(total) : Number.NaN;
}

const opText: Record<string, string> = { ">": ">", ">=": "≥", "<": "<", "<=": "≤", "==": "=", "!=": "≠" };

/** One line saying what the monitor watches: "cpu avg > 0.8 over 5m". */
export function describe(m: MonitorInput): string {
  const win = fmtSeconds(m.windowSeconds) || "the default window";
  const op = opText[m.op || ">"] ?? m.op;
  switch (m.kind) {
    case "metric":
      return `${m.query || "?"} ${m.aggregate || "avg"} ${op} ${m.threshold ?? 0} over ${win}${m.across && m.across !== "each" ? ` (${m.across} of series)` : ""}`;
    case "logs":
      return `${m.query ? `“${m.query}”` : "Any log line"} ${op} ${m.threshold ?? 0} lines in ${win}`;
    case "absence":
      return `No ${m.signal === "logs" ? "log lines" : "metric samples"}${m.query ? ` for “${m.query}”` : ""} for ${win}`;
    case "uptime":
      return `${m.method || "GET"} ${m.url || "?"}${m.threshold ? ` slower than ${m.threshold}ms` : ""}${m.keyword ? ` without “${m.keyword}”` : ""}`;
    case "query":
      return `${m.query || "?"} ${op} ${m.threshold ?? 0} over ${win}${m.across && m.across !== "each" ? ` (${m.across} of series)` : ""}`;
    case "cron": {
      const grace = m.cron?.graceSeconds ? `, ${fmtSeconds(m.cron.graceSeconds)} grace` : "";
      if (m.cron?.source !== "heartbeat") return `Runs of the cron service on time and successful${grace}`;
      return `Heartbeat ${m.cron.schedule || (m.cron.periodSeconds ? `every ${fmtSeconds(m.cron.periodSeconds)}` : "?")}${grace}`;
    }
  }
}

export function blank(kind: MonitorKind, scope: { environmentId?: string; serviceId?: string } = {}): MonitorInput {
  const base: MonitorInput = { name: "", kind, enabled: true, notify: true, severity: "warning", op: ">", ...scope };
  switch (kind) {
    case "metric":
      return { ...base, query: scope.serviceId ? `cpu service=${scope.serviceId}` : "cpu", aggregate: "avg", across: "each", threshold: 0.8 };
    case "logs":
      return { ...base, query: scope.serviceId ? `level>=error service=${scope.serviceId}` : "level>=error", threshold: 10 };
    case "absence":
      return { ...base, query: scope.serviceId ? `cpu service=${scope.serviceId}` : "cpu", signal: "metrics" };
    case "uptime":
      return { ...base, url: "https://", method: "GET", expectStatus: "200-399", op: undefined };
    case "query":
      return { ...base, query: "http rollup histogram(total_duration) | p95", across: "each", threshold: 500 };
    case "cron":
      return { ...base, op: undefined, cron: scope.serviceId ? { source: "service" } : { source: "heartbeat", schedule: "0 * * * *" } };
  }
}

/** The editable part of a saved monitor. */
export function toInput(m: Monitor): MonitorInput {
  const { id: _id, projectId: _p, createdBy: _c, createdAt: _ca, updatedAt: _u, state: _s, ...rest } = m;
  return rest;
}

/** Switching kind keeps the shared fields and takes the new kind's defaults for the rest. */
export function changeKind(d: MonitorInput, kind: MonitorKind): MonitorInput {
  const fresh = blank(kind, { environmentId: d.environmentId, serviceId: d.serviceId });
  return { ...fresh, name: d.name, severity: d.severity, enabled: d.enabled, notify: d.notify, intervalSeconds: d.intervalSeconds, windowSeconds: d.windowSeconds, forSeconds: d.forSeconds, keepFiringForSeconds: d.keepFiringForSeconds, repeatSeconds: d.repeatSeconds };
}

/** Client-side checks the server would refuse anyway, shown as you type. */
export function draftErrors(d: MonitorInput): Partial<Record<keyof MonitorInput, string>> {
  const e: Partial<Record<keyof MonitorInput, string>> = {};
  if (!d.name.trim()) e.name = "Name the monitor";
  if (d.kind === "metric" && (!d.query?.trim() || d.query.trim().split(/\s+/)[0]!.includes("="))) e.query = "Start with the metric name, like: cpu service=…";
  if (d.kind === "uptime" && !/^https?:\/\/\S+\.\S+/.test(d.url ?? "")) e.url = "An http:// or https:// address, like https://example.com/health";
  if (d.kind === "cron") Object.assign(e, cronErrors(d));
  for (const k of ["intervalSeconds", "windowSeconds", "forSeconds", "keepFiringForSeconds"] as const) if (Number.isNaN(d[k])) e[k] = "Use 30s, 5m, 1h or 1d";
  return e;
}

/** The unit a monitor's value is in, from its kind and metric name. */
export function unitOf(m: Pick<MonitorInput, "kind" | "query">): "count" | "ms" | "bytes" | "bps" | "cores" | "none" {
  if (m.kind === "logs") return "count";
  if (m.kind === "uptime") return "ms";
  if (m.kind === "query") return /total_duration|duration_ms|p\d\d/.test(m.query ?? "") && !/to %|\/ \(/.test(m.query ?? "") ? "ms" : "none";
  const name = (m.query ?? "").trim().split(/\s+/)[0] ?? "";
  if (/memory|bytes/.test(name)) return "bytes";
  if (/_bps$/.test(name)) return "bps";
  if (name === "cpu") return "cores";
  return "none";
}
