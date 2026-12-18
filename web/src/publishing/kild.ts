// "Also serve Kild through Cloudflare Tunnel / Tailscale" (D138,
// core/api/ops_publish_kild.go): Kild's own dashboard and API at a name
// through an exposure, besides the address the server listens on. The API
// (read, dry-run check, set) and the pure helpers of the name picker.
// ?mock=1 uses ./kildMock.ts.
import * as sdk from "@/gen/api/sdk.gen";
import type { KildPutInBody, KildServe, KildServing } from "@/gen/api/types.gen";
import { arr, backendOf, o } from "@/traces/http";

export type { KildServe, KildServing };
export type KildSetBody = KildPutInBody;
export interface KildSetResult {
  serving: KildServing;
  /** What happened to server.public_url. */
  publicUrlChange?: "set" | "reset" | "locked" | "";
}

export interface KildApi {
  get(): Promise<KildServing>;
  /** dryRun checks the name only (a refused name rejects with the server's what, why and fix). */
  set(body: KildSetBody): Promise<KildSetResult>;
}

/** Huma lists may be null: every list here is an array. */
const norm = (v: KildServing): KildServing => ({ ...v, items: arr(v.items).map((i) => ({ ...i, suffixes: arr(i.suffixes) })) });

const live: KildApi = {
  get: async () => norm((await sdk.getPublishingKild({ ...o })).data),
  set: async (body) => {
    const r = (await sdk.setPublishingKild({ ...o, body })).data;
    return { serving: norm(r.serving), publicUrlChange: r.publicUrlChange };
  },
};

const b = backendOf<KildApi>(live, () => import("./kildMock").then((m) => m.mockKildApi()));
/** Use this, never `live` or the mock directly. */
export const kildApi = b.api;
/** Tests: replace the backend. */
export const setKildApi = b.setOverride;

export const kildKeys = {
  all: ["publishing", "kild"] as const,
  check: (via: string, host: string) => ["publishing", "kild", "check", via, host] as const,
};

// ---- the name picker ----

/** One suffix a name can be made under, with what choosing it costs. */
export interface KildSuffix {
  suffix: string;
  /** Shown beside the choice. */
  note: string;
}

/**
 * The suffixes offered for an exposure, best first. Cloudflare: the wildcard's
 * base (its record and tunnel rule already cover the name), then the zone
 * (one DNS record). Tailscale: the tailnet's name. Empty: not known yet, so
 * the whole name is typed.
 */
export function suffixesOf(k: Pick<KildServe, "kind" | "suffixes" | "wildcard">): KildSuffix[] {
  const out: KildSuffix[] = [];
  const add = (suffix: string | undefined, note: string) => {
    const s = (suffix ?? "").trim().toLowerCase().replace(/^\*\./, "").replace(/\.$/, "");
    if (s && !out.some((x) => x.suffix === s)) out.push({ suffix: s, note });
  };
  if (k.kind === "cf") {
    add(k.wildcard, "Under the wildcard: no new DNS record");
    for (const z of k.suffixes ?? []) add(z, "In the zone: Kild adds one DNS record");
  } else for (const t of k.suffixes ?? []) add(t, "On your tailnet");
  return out;
}

/** kild.apps.example.com → { label: "kild", suffix: "apps.example.com" } with the longest suffix that fits; no fit: the whole name as the label. */
export function splitHost(host: string, suffixes: readonly KildSuffix[]): { label: string; suffix: string } {
  const h = normalHost(host);
  const fit = suffixes
    .filter((s) => h.endsWith(`.${s.suffix}`))
    .sort((x, y) => y.suffix.length - x.suffix.length)[0];
  return fit ? { label: h.slice(0, -fit.suffix.length - 1), suffix: fit.suffix } : { label: h, suffix: "" };
}

/** What someone typed or pasted (a URL, upper case, a trailing dot) as a bare name. */
export const normalHost = (s: string) =>
  s
    .trim()
    .toLowerCase()
    .replace(/^[a-z]+:\/\//, "")
    .replace(/\/.*$/, "")
    .replace(/^\.+|\.+$/g, "");

/** The full name: the label under the suffix, unless the label already ends with it (a pasted full name). */
export function joinHost(label: string, suffix: string): string {
  const l = normalHost(label);
  if (!suffix || !l) return l;
  return l === suffix || l.endsWith(`.${suffix}`) ? l : `${l}.${suffix}`;
}

const LABEL = /^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$/;

/**
 * Why a name can't be used, as far as the browser can tell (the server's
 * check decides the rest: the zone, depth, names already taken). null: fine
 * so far. Each message says what is wrong and what to type instead.
 */
export function kildHostError(label: string, suffix: string, kind: KildServe["kind"]): string | null {
  const l = normalHost(label);
  if (!l) return suffix ? `Type the first part of the name, like kild (it becomes kild.${suffix}).` : "Type the full name, like kild.example.com.";
  const host = joinHost(l, suffix);
  const first = suffix && host !== suffix ? host.slice(0, -suffix.length - 1) : host;
  if (host === suffix) return `${suffix} itself can't be Kild's name: put a label in front, like kild.${suffix}.`;
  if (first.includes("*")) return "A wildcard can't be Kild's name: the dashboard is served at one name, like kild.";
  if (/[:/@\s]/.test(first)) return "Use a DNS name only: no port, path or spaces (the tunnel always answers on 443).";
  const parts = first.split(".");
  const bad = parts.find((p) => !LABEL.test(p));
  if (bad !== undefined) return `“${bad || "."}” isn't a DNS label: use letters, digits and dashes, not starting or ending with a dash.`;
  if (suffix && parts.length > 1) {
    const flat = parts.join("-");
    return kind === "ts" ? `A tailnet name is one label: use ${flat}.${suffix}.` : `Use one label, like ${flat}.${suffix}: Cloudflare's certificate covers one level under ${suffix}.`;
  }
  if (!suffix && parts.length < 2) return "Type the full name with its domain, like kild.example.com.";
  if (host.length > 253) return "The name is longer than 253 characters: shorten it.";
  return null;
}

/** Who reaches the sign-in page once it is on, in a few words and in full. */
export function reachOf(k: Pick<KildServe, "kind" | "reach">): { short: string; long: string; public: boolean } {
  if (k.kind === "cf")
    return {
      short: "Reachable from the internet",
      long: "Anyone on the internet who has this address reaches Kild's sign-in page and API. Accounts, passwords and API tokens are the only lock unless Cloudflare Access is in front.",
      public: true,
    };
  if (k.reach === "internet")
    return {
      short: "Reachable from the internet (Funnel)",
      long: "This Tailscale uses Funnel, so anyone on the internet who has this address reaches Kild's sign-in page and API, not only your tailnet. Turn Funnel off on it to keep Kild on the tailnet.",
      public: true,
    };
  return {
    short: "Reachable on your tailnet",
    long: "Devices on your tailnet that your Tailscale access rules let reach this machine get Kild's sign-in page and API. Nothing opens to the internet.",
    public: false,
  };
}

/** The exposure's kind in words. */
export const kildKindLabel = (k: Pick<KildServe, "kind">) => (k.kind === "cf" ? "Cloudflare Tunnel" : "Tailscale");

/** The state as a pill: its words and tone. */
export function kildState(k: Pick<KildServe, "state">): { label: string; tone: "ok" | "wait" | "bad" | "off" } {
  switch (k.state) {
    case "ready":
      return { label: "Live", tone: "ok" };
    case "pending":
      return { label: "Publishing", tone: "wait" };
    case "error":
      return { label: "Not served", tone: "bad" };
    case "unknown":
      return { label: "Unknown", tone: "wait" };
    default:
      return { label: "Off", tone: "off" };
  }
}

/** Whether the dashboard is open at this very name now (turning it off would cut this page off). */
export const isCurrentHost = (host: string, here = typeof location === "undefined" ? "" : location.hostname) => !!host && normalHost(host) === here.toLowerCase();
