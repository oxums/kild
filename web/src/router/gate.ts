// Pure helpers of the edge gate's UI (D197, D198, D200): rate limits and
// challenges in words, the "looks like an API" warning, firewall presets as
// ordinary rules, and GeoIP rows as DownloadRow states.
import type { DownloadState } from "@/ui/download-row";
import type { Action, Cond, Rule } from "./api";
import type { GeoIPDatabase, GeoIPFile } from "./gateApi";

const perWord = { second: "second", minute: "minute", hour: "hour", day: "day" } as const;

/** "client address", "the Authorization token", "header X-Api-Key". */
export function keyLabel(key = "ip"): string {
  if (key === "token") return "token";
  if (key.startsWith("header:")) return `header ${key.slice(7)}`;
  return "client address";
}

export function describeRate(a: Action): string {
  const over = a.over === "challenge" ? ", then challenge" : a.over === "delay" ? ", then slow down" : `, then ${a.status ?? 429}`;
  const burst = a.burst && a.burst !== a.rate ? ` (burst ${a.burst})` : "";
  return `${a.rate ?? "?"} per ${perWord[a.per ?? "minute"]} per ${keyLabel(a.key)}${burst}${over}`;
}

export function describeChallenge(a: Action): string {
  const life = a.clearance ? ` for ${clearanceText(a.clearance)}` : "";
  return `${a.mode === "checkbox" ? "Tick a box" : "Prove human"}${life}${a.bindAddress ? ", tied to the address" : ""}`;
}

export function clearanceText(s: number): string {
  if (s % 86400 === 0) return `${s / 86400} d`;
  if (s % 3600 === 0) return `${s / 3600} h`;
  if (s % 60 === 0) return `${s / 60} min`;
  return `${s} s`;
}

const apiPath = /^\/(api|graphql|v\d+|rpc|trpc|webhooks?|hooks)(\/|$)/i;

/**
 * Whether a challenge rule's condition can catch API calls: programs cannot
 * solve a challenge, so they would get 403. True when nothing excludes an
 * API-looking path (no condition, or one that matches /api, /v1, /graphql…).
 */
export function looksLikeApi(when?: Cond): boolean {
  if (!when) return true;
  const any = !!when.any?.length;
  const tests = when.all ?? when.any ?? [when];
  const vals = (t: Cond) => (t.values?.length ? t.values : [t.value ?? ""]);
  const api = (t: Cond) => vals(t).some((v) => apiPath.test(v) || v === "/" || v === "/*" || (t.op === "regex" && /api|graphql/i.test(v)));
  // "path is not /api/…" keeps programs out of it (in an All group).
  if (!any && tests.some((t) => t.field === "path" && t.not && api(t))) return false;
  const paths = tests.filter((t) => t.field === "path" && !t.not);
  if (!paths.length) return true; // nothing narrows the path
  return any ? paths.some(api) : paths.every(api);
}

// ---- firewall presets: each adds normal rules ----

/** Block requests from these countries (ISO codes). */
export function blockCountries(codes: string[]): Omit<Rule, "id"> {
  return { name: "Block countries", when: { field: "country", op: "in", values: codes.map((c) => c.trim().toUpperCase()).filter(Boolean) }, then: { type: "block", status: 403 } };
}

/** Let only these addresses or ranges in. */
export function allowOnly(ranges: string[]): Omit<Rule, "id"> {
  return { name: "Allow only these addresses", when: { field: "ip", op: "cidr", values: ranges.map((r) => r.trim()).filter(Boolean), not: true }, then: { type: "block", status: 403 } };
}

/** ISO 3166-1 alpha-2, or "EU"/"AP"-style placeholders DB-IP never uses. */
export const validCountry = (c: string) => /^[A-Z]{2}$/.test(c.trim().toUpperCase());

// ---- GeoIP rows ----

export function dbState(d: GeoIPDatabase): DownloadState {
  switch (d.state) {
    case "downloading":
      return { kind: "downloading", done: d.done ?? 0, total: d.total || undefined };
    case "installed":
      return { kind: "installed", version: d.version ?? "", size: d.size, date: d.built };
    case "update":
      return { kind: "update", version: d.version ?? "", latest: d.latest ?? "", size: d.size, date: d.built };
    case "failed":
      return { kind: "failed", what: d.problem?.what ?? "Download failed", why: d.problem?.why, fix: d.problem?.fix };
    default:
      return { kind: "missing" };
  }
}

/** An admin's own file as a row: in use, or what is wrong with it. */
export function fileState(f: GeoIPFile): DownloadState {
  if (f.error && !f.loaded) return { kind: "failed", what: "Kild cannot use this file", why: f.error, fix: `Fix the file, or point ${f.setting} at another one` };
  if (f.error) return { kind: "failed", what: "The new file is broken; the one loaded before stays in use", why: f.error, fix: "Replace the file with a valid .mmdb" };
  return { kind: "installed", version: f.type ?? "MMDB", size: f.size, date: f.built };
}
