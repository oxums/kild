// Pure helpers for the Access tab and share links (D199): countdowns that keep
// their width, lifetimes inside share.max_lifetime, and policy edits that
// mirror core/access/policy.go Validate so mistakes show before staging.
import type { AccessDefaultScope, AccessPolicy, AccessReady, AccessView, ProjectDflt } from "@/gen/api/types.gen";

// ---- time ----

const pad = (n: number) => String(n).padStart(2, "0");

/**
 * Time left on a link, in at most 8 characters so a fixed-width, tabular
 * column never moves: "6d 23h", "5h 03m", "04:59", then "Expired".
 */
export function countdown(ms: number): string {
  if (!(ms > 0)) return "Expired";
  const s = Math.ceil(ms / 1000);
  const d = Math.floor(s / 86_400);
  const h = Math.floor((s % 86_400) / 3600);
  const m = Math.floor((s % 3600) / 60);
  if (d > 0) return `${d}d ${pad(h)}h`;
  if (h > 0) return `${h}h ${pad(m)}m`;
  return `${pad(m)}:${pad(s % 60)}`;
}

/** A duration in words: "15 min", "1 hour", "7 days", "1 day 6 hours". */
export function durationWords(seconds: number): string {
  const s = Math.max(0, Math.round(seconds));
  const unit = (n: number, one: string) => `${n} ${one}${n === 1 ? "" : "s"}`;
  if (s < 3600) return `${Math.max(1, Math.round(s / 60))} min`;
  if (s < 86_400) {
    const h = Math.floor(s / 3600);
    const m = Math.round((s % 3600) / 60);
    return m ? `${unit(h, "hour")} ${m} min` : unit(h, "hour");
  }
  const d = Math.floor(s / 86_400);
  const h = Math.round((s % 86_400) / 3600);
  return h ? `${unit(d, "day")} ${unit(h, "hour")}` : unit(d, "day");
}

// ---- lifetimes ----

export const MIN_LIFETIME = 60;

/** ui.share.lifetime_presets' default: the Share and Extend presets. */
export const DEFAULT_LIFETIMES = "15m,1h,1d,7d";

/** A preset as a segment or menu row: its short label ("15m", "1d") and seconds. */
export interface Preset {
  label: string;
  seconds: number;
}

/**
 * A comma-separated list of m/h/d durations ("15m,1h,7d") in seconds, in
 * order, without repeats. Bad entries are skipped; "0" counts only with
 * zero (session presets: 0 is access.session.max_age). Nothing valid left:
 * the fallback list.
 */
export function parseDurations(text: string | null | undefined, fallback: string, zero = false): number[] {
  const out: number[] = [];
  for (const raw of (text ?? "").split(",")) {
    const t = raw.trim().toLowerCase();
    const m = /^(\d+)([mhd])$/.exec(t);
    const s = t === "0" && zero ? 0 : m ? Number(m[1]) * UNIT_SECONDS[m[2] as Unit] : NaN;
    if (Number.isSafeInteger(s) && (s > 0 || (zero && s === 0)) && !out.includes(s)) out.push(s);
  }
  return out.length || text === fallback ? out : parseDurations(fallback, fallback, zero);
}

/** Seconds as presets with their short labels. */
export const presetsOf = (list: number[]): Preset[] => list.map((seconds) => ({ label: sessionLabel(seconds), seconds }));

export type Unit = "m" | "h" | "d";
export const UNIT_SECONDS: Record<Unit, number> = { m: 60, h: 3600, d: 86_400 };

/** A lifetime inside [1 min, share.max_lifetime]. */
export function clampLifetime(seconds: number, maxSeconds: number): number {
  if (!Number.isFinite(seconds)) return Math.min(3600, maxSeconds);
  return Math.min(Math.max(Math.round(seconds), MIN_LIFETIME), Math.max(MIN_LIFETIME, maxSeconds));
}

/** Why a custom lifetime can't be used, with the fix; null when it can. */
export function lifetimeError(seconds: number, maxSeconds: number): string | null {
  if (!Number.isFinite(seconds) || seconds <= 0) return "Type how long the link works, e.g. 3 hours.";
  if (seconds < MIN_LIFETIME) return "A link works for at least one minute.";
  if (seconds > maxSeconds) return `At most ${durationWords(maxSeconds)} (share.max_lifetime). Pick a shorter time, or raise the setting.`;
  return null;
}

/** Why extending by `by` is refused (the result would pass share.max_lifetime from now); false when it is fine. */
export function extendBlocked(expiresAt: string, by: number, maxSeconds: number, now = Date.now()): string | false {
  const left = Math.max(0, (Date.parse(expiresAt) - now) / 1000);
  return left + by > maxSeconds ? `It would work for more than ${durationWords(maxSeconds)} from now (share.max_lifetime)` : false;
}

/** The preset that matches a lifetime, else "custom". */
export const presetOf = (seconds: number, presets: Preset[]) => presets.find((p) => p.seconds === seconds)?.label ?? "custom";

/** Uses as "2/5", or "2" with no limit. */
export const usesLabel = (uses: number, max?: number) => (max ? `${uses}/${max}` : String(uses));

// ---- policies ----

export type MethodKey = "kild" | "sso" | "email" | "password" | "tailscale" | "addresses" | "tokens";
export const METHOD_KEYS: MethodKey[] = ["kild", "sso", "email", "password", "tailscale", "addresses", "tokens"];
/** The methods with an allow-list. */
export type AllowKey = "kild" | "sso" | "email" | "tailscale";

export const PUBLIC: AccessPolicy = { protected: false, methods: {} };

export function methodOn(p: AccessPolicy, k: MethodKey): boolean {
  const m = p.methods ?? {};
  if (k === "password" || k === "tokens") return !!m[k];
  if (k === "addresses") return Array.isArray(m.addresses);
  return m[k] != null;
}

/** Turns a way in on or off; an allow-list turned back on starts empty. */
export function setMethod(p: AccessPolicy, k: MethodKey, on: boolean): AccessPolicy {
  const methods = { ...p.methods };
  if (!on) delete methods[k];
  else if (k === "password" || k === "tokens") methods[k] = true;
  else if (k === "addresses") methods.addresses = methods.addresses ?? [];
  else methods[k] = methods[k] ?? {};
  return { ...p, methods };
}

export function allowOf(p: AccessPolicy, k: AllowKey): string[] {
  return p.methods?.[k]?.allow ?? [];
}

export function setAllow(p: AccessPolicy, k: AllowKey, allow: string[]): AccessPolicy {
  return { ...p, methods: { ...p.methods, [k]: { ...p.methods?.[k], allow: allow.length ? allow : undefined } } };
}

export function setList(p: AccessPolicy, k: "hosts" | "paths" | "bypass", list: string[]): AccessPolicy {
  return { ...p, [k]: list.length ? list : undefined };
}

export function setAddresses(p: AccessPolicy, list: string[]): AccessPolicy {
  return { ...p, methods: { ...p.methods, addresses: list } };
}

/** Adds a suggestion to a list once. */
export const addOnce = (list: string[] | null | undefined, v: string) => (list?.includes(v) ? list : [...(list ?? []), v]);

/** Suggestions not in the list yet. */
export const freshSuggestions = (suggest: string[] | null | undefined, list: string[] | null | undefined) => (suggest ?? []).filter((s) => !list?.includes(s));

/** The ways in that are on, in card order. */
export const methodsOn = (p: AccessPolicy) => METHOD_KEYS.filter((k) => methodOn(p, k));

export const METHOD_LABEL: Record<MethodKey, string> = {
  kild: "Kild account",
  sso: "Single sign-on",
  email: "Emailed code",
  password: "Password",
  tailscale: "Tailnet",
  addresses: "Addresses",
  tokens: "Machine tokens",
};

/** One line for a policy: "Public", "Protected · Kild account, Password". */
export function summary(p: AccessPolicy | undefined): string {
  if (!p?.protected) return "Public";
  const on = methodsOn(p).map((k) => METHOD_LABEL[k]);
  return on.length ? `Protected · ${on.join(", ")}` : "Protected · no way in yet";
}

// ---- defaults (D313): the nearest scope that sets one decides ----

/** A scope a default is set at; the instance's id is "". */
export type ScopeAt = Pick<AccessDefaultScope, "kind" | "id">;

/** As ?scope= in Settings, and as a row's key: "instance", "workspace:<id>". */
export const scopeText = (s: ScopeAt) => (s.id ? `${s.kind}:${s.id}` : s.kind);

/** In a sentence: "this instance", "the Acme workspace". */
export const scopeName = (s: ScopeAt & { name: string }) => (s.kind === "instance" ? "this instance" : `the ${s.name} ${s.kind}`);

/** Top down: the instance, then each workspace followed by its projects, by name. */
export function scopeTree(scopes: readonly AccessDefaultScope[]): AccessDefaultScope[] {
  const byName = (a: AccessDefaultScope, b: AccessDefaultScope) => a.name.localeCompare(b.name) || a.id.localeCompare(b.id);
  const projects = scopes.filter((s) => s.kind === "project").sort(byName);
  const workspaces = scopes.filter((s) => s.kind === "workspace").sort(byName);
  const listed = new Set(workspaces.map((w) => w.id));
  return [
    ...scopes.filter((s) => s.kind === "instance"),
    ...workspaces.flatMap((w) => [w, ...projects.filter((p) => p.workspaceId === w.id)]),
    ...projects.filter((p) => !listed.has(p.workspaceId ?? "")), // a token's own project, alone
  ];
}

/** The scopes above one that set a default, nearest first, as far as one that applies everywhere. */
export function above(s: AccessDefaultScope, all: readonly AccessDefaultScope[]): AccessDefaultScope[] {
  const up = [s.kind === "project" ? all.find((x) => x.kind === "workspace" && x.id === s.workspaceId) : undefined, s.kind === "instance" ? undefined : all.find((x) => x.kind === "instance")];
  const out: AccessDefaultScope[] = [];
  for (const x of up) {
    if (!x?.set || (x.previewsOnly && out.length)) continue; // previews are the nearer one's already
    out.push(x);
    if (!x.previewsOnly) break;
  }
  return out;
}

/** One line for a scope's row: its own default, or what it follows from above. */
export function defaultLine(s: AccessDefaultScope, all: readonly AccessDefaultScope[]): string {
  if (s.set) return `${s.default ? summary(s.default.policy) : "Set by its admins"}${s.previewsOnly ? " · PR previews only" : ""}`;
  const up = above(s, all);
  if (!up.length) return s.kind === "instance" ? "None: services without their own policy are public" : "None set here or above: public";
  const names = up.map((x) => `${scopeName(x)}${x.previewsOnly ? " in PR previews" : up.length > 1 ? " elsewhere" : ""}`);
  return `Follows ${names.join(", ")}${up.at(-1)!.previewsOnly ? ", public elsewhere" : ""}`;
}

/** Whether the default that decides here protects: true, false, or undefined when it can't be told (set by someone else). */
function protects(chain: readonly (ProjectDflt | "unknown" | null | undefined)[], preview: boolean): boolean | undefined {
  for (const d of chain) {
    if (d === "unknown") return undefined;
    if (d && (!d.previewsOnly || preview)) return d.policy.protected;
  }
  return false;
}

/**
 * What a new default (null: none) does to the services that follow it, as the
 * server judges it: "opens" makes protected ones public, "protects" makes
 * production ask. Where what is above can't be seen, a change that may do
 * either counts.
 */
export function changeEffect(s: AccessDefaultScope, next: ProjectDflt | null, all: readonly AccessDefaultScope[]): "opens" | "protects" | null {
  const up = above({ ...s, set: false }, all).map((x) => x.default ?? ("unknown" as const));
  const was = (preview: boolean) => protects([s.default, ...up], preview);
  const now = (preview: boolean) => protects([next, ...up], preview);
  if ([false, true].some((p) => was(p) !== false && now(p) === false)) return "opens";
  return was(false) !== true && now(false) === true ? "protects" : null;
}

/** What a service's Access tab says about the default: which it follows, or would. */
export function defaultNote(v: Partial<Pick<AccessView, "default" | "defaultFrom">>, own: boolean): string {
  if (!v.default || !v.defaultFrom) return own ? "No default is set above it." : "No default is set, so services without their own policy are public.";
  const from = scopeName(v.defaultFrom);
  return own ? `Has its own policy, so the default of ${from} doesn't apply.` : `Follows the default of ${from}: ${summary(v.default.policy)}.`;
}

/** A comparable form: empty lists and off methods dropped, keys sorted. */
export function canonical(p: AccessPolicy | null | undefined): string {
  if (!p) return "null";
  const clean = (v: unknown): unknown => {
    if (Array.isArray(v)) return v.length ? v : undefined;
    if (v && typeof v === "object") {
      const out: Record<string, unknown> = {};
      for (const k of Object.keys(v).sort()) {
        const c = clean((v as Record<string, unknown>)[k]);
        if (c !== undefined && c !== false && !(k === "sessionSeconds" && c === 0)) out[k] = c;
      }
      return out;
    }
    return v;
  };
  // Addresses on with an empty list still means "on" while editing.
  return JSON.stringify(clean({ ...p, methods: { ...p.methods, addresses: p.methods?.addresses?.length ? p.methods.addresses : undefined } }));
}

const EMAIL = /^[^@\s]+@[^@\s]+\.[^@\s]+$/;
const DOMAIN = /^@[^@\s]+\.[^@\s]+$/;
/** An allow entry: an email, an @domain or *. */
export const validAllow = (a: string) => a === "*" || EMAIL.test(a) || DOMAIN.test(a);
/** A path pattern: /exact, /prefix/ or /prefix/* (no query, no other *). */
export const validPath = (p: string) => p.startsWith("/") && !/[?#\\ ]/.test(p) && !(p.endsWith("/*") ? p.slice(0, -2) : p).includes("*");

/**
 * What the server would refuse at stage (core/access Validate), keyed by
 * field. Addresses and readiness are left to the server and the cards.
 */
export function policyErrors(p: AccessPolicy): Partial<Record<MethodKey | "methods" | "paths" | "bypass" | "hosts", string>> {
  const out: Partial<Record<MethodKey | "methods" | "paths" | "bypass" | "hosts", string>> = {};
  if (!p.protected) return out;
  if (!methodsOn(p).some((k) => k !== "addresses" || (p.methods.addresses?.length ?? 0) > 0)) out.methods = "Turn on at least one way in, or make the service public.";
  if (methodOn(p, "email") && !allowOf(p, "email").length) out.email = "List who may get a code: emails, @domains, or * for anyone with an inbox.";
  for (const k of ["kild", "sso", "email", "tailscale"] as const) {
    const bad = allowOf(p, k).find((a) => !validAllow(a));
    if (bad) out[k] = `“${bad}” is not an email, an @domain or *.`;
  }
  for (const k of ["paths", "bypass"] as const) {
    const bad = p[k]?.find((x) => !validPath(x));
    if (bad) out[k] = `“${bad}” is not a path pattern: write /exact, /prefix/ or /prefix/* (no query, no other *).`;
  }
  const host = p.hosts?.find((h) => !h || /[/:* ]/.test(h));
  if (host !== undefined) out.hosts = `“${host}” is not a domain of this service: no scheme, port or path.`;
  return out;
}

/**
 * Why a way in can't be used on this instance, with the fix (setting keys
 * become links through SettingText); false when it can.
 */
export function methodBlocked(k: MethodKey, ready: AccessReady | undefined): string | false {
  if (!ready) return false;
  const publicUrl = "Needs Kild's own address to hand the sign-in over: set server.public_url (kild config set server.public_url https://kild.example.com).";
  switch (k) {
    case "email":
      return ready.email ? false : "Needs SMTP to send codes: set it up in Settings › Notifications, or kild config set notify.smtp.host smtp.example.com.";
    case "kild":
      return ready.publicUrl ? false : publicUrl;
    case "sso":
      if (!ready.publicUrl) return publicUrl;
      return ready.sso?.length ? false : "No single sign-on provider yet: an admin adds one in Team › Single sign-on.";
    case "tailscale":
      return ready.tailscale
        ? false
        : "Tailnet identities are trusted only while net.publish.exposure_only is on (otherwise a request could skip the Tailscale front). Turn it on in Settings, or kild config set net.publish.exposure_only true.";
    default:
      return false;
  }
}

/** ui.access.session_presets' default (0: access.session.max_age). */
export const DEFAULT_SESSIONS = "0,1h,8h,1d,7d,30d";

/** Short label for a session preset. */
export function sessionLabel(seconds: number): string {
  if (!seconds) return "Default";
  if (seconds % 86_400 === 0) return `${seconds / 86_400}d`;
  if (seconds % 3600 === 0) return `${seconds / 3600}h`;
  return `${Math.round(seconds / 60)}m`;
}
