// Pure logic for the API tokens screen: token states and countdowns, binding
// labels, scope / expiry / grace presets, the client-side copy of core/tokens'
// glob and "pins a repository" rules (so the trust wizard previews exactly
// what the server will accept), the GitHub Actions rule builder, example
// subjects, the workflow snippet and JWT / claims parsing. No React here.
import type { Environment, Project } from "@/api/types";
import type { CreatableType, ScopeInfo, Token, TokenLimits, TokenType, Trust, TrustInput } from "./types";

export const MIN = 60_000;
export const HOUR = 60 * MIN;
export const DAY = 24 * HOUR;

// ---------------------------------------------------------------- token types

export const TYPE_LABEL: Record<TokenType, string> = { pat: "Personal", prj: "Project", dep: "Deploy", fed: "Federated", oauth: "App" };

/** One line per creatable type, shown under the type picker. */
export const TYPE_BLURB: Record<CreatableType, string> = {
  pat: "Acts as you everywhere you have access. For your own scripts and the CLI.",
  prj: "Bound to one environment or a whole project. For CI that deploys one app.",
  dep: "Bound to one environment and can only read and deploy. The safest choice for CI.",
};

/** Chip colours from the design tokens (metric colours double as categorical hues). */
export const TYPE_TONE: Record<TokenType, string> = {
  pat: "bg-cpu/14 text-cpu",
  prj: "bg-ram/16 text-ram",
  dep: "bg-net-in/14 text-net-in",
  fed: "bg-net-out/15 text-net-out",
  oauth: "bg-white/[0.07] text-fg-muted",
};

// ---------------------------------------------------------------- states

export type TokenState = "active" | "expired" | "revoked";

export function tokenState(t: Pick<Token, "revokedAt" | "expiresAt">, now = Date.now()): TokenState {
  if (t.revokedAt) return "revoked";
  if (Date.parse(t.expiresAt) <= now) return "expired";
  return "active";
}

/** Why an inactive token is greyed out: "Revoked 3d ago", "Expired 2h ago". */
export function inactiveReason(t: Pick<Token, "revokedAt" | "expiresAt">, now = Date.now()): string | null {
  const s = tokenState(t, now);
  if (s === "revoked") return `Revoked ${ago(Date.parse(t.revokedAt!), now)}`;
  if (s === "expired") return `Expired ${ago(Date.parse(t.expiresAt), now)}`;
  return null;
}

export type ExpiryTone = "ok" | "warn" | "danger" | "off";

/** Countdown colour: danger under a day, warn within `warnDays`. */
export function expiryTone(t: Pick<Token, "revokedAt" | "expiresAt">, warnDays: number, now = Date.now()): ExpiryTone {
  if (tokenState(t, now) !== "active") return "off";
  const left = Date.parse(t.expiresAt) - now;
  if (left < DAY) return "danger";
  if (left < warnDays * DAY) return "warn";
  return "ok";
}

/** "in 5d", "in 3h 20m", "in 12m", "in 40s". Compact, so the column never jumps much. */
export function countdown(iso: string, now = Date.now()): string {
  const ms = Date.parse(iso) - now;
  if (ms <= 0) return "expired";
  if (ms < MIN) return `in ${Math.max(1, Math.round(ms / 1000))}s`;
  if (ms < HOUR) return `in ${Math.round(ms / MIN)}m`;
  if (ms < DAY) {
    const total = Math.round(ms / MIN);
    const h = Math.floor(total / 60);
    const m = total % 60;
    return m ? `in ${h}h ${m}m` : `in ${h}h`;
  }
  const d = Math.round(ms / DAY);
  return d >= 365 ? `in ${(d / 365).toFixed(d % 365 ? 1 : 0)}y` : `in ${d}d`;
}

export function ago(t: number, now = Date.now()): string {
  const s = Math.round((now - t) / 1000);
  if (s < 30) return "just now";
  if (s < 3600) return `${Math.max(1, Math.round(s / 60))}m ago`;
  if (s < 86400) return `${Math.round(s / 3600)}h ago`;
  return `${Math.round(s / 86400)}d ago`;
}

/** A full local date and time for tooltips. */
export const fullDate = (iso: string) => new Date(iso).toLocaleString(undefined, { dateStyle: "medium", timeStyle: "short" });

// ---------------------------------------------------------------- binding

export interface Directory {
  projects: Project[];
  environments: Environment[];
}

/** Where a token (or trust rule) may act: "Everywhere you may act", "shop / production", "shop (whole project)". */
export function bindingLabel(t: { type?: TokenType; environmentId?: string; projectId?: string }, dir: Directory | undefined): string {
  if (t.type === "pat") return "Everywhere you may act";
  if (t.type === "oauth") return "What the app was granted";
  const env = t.environmentId ? dir?.environments.find((e) => e.id === t.environmentId) : undefined;
  const pid = env?.projectId ?? t.projectId;
  const proj = pid ? dir?.projects.find((p) => p.id === pid) : undefined;
  if (t.environmentId) return `${proj?.name ?? pid ?? "?"} / ${env?.name ?? t.environmentId}`;
  if (pid) return `${proj?.name ?? pid} (whole project)`;
  return "Everywhere you may act";
}

// ---------------------------------------------------------------- scopes

export interface ScopePreset {
  id: "full" | "read" | "deploy" | "custom";
  label: string;
  scopes: string[];
  hint: string;
}

/** Presets per type. Deploy tokens may only read and deploy, so "full" is not offered there. */
export function scopePresets(type: CreatableType | "fed"): ScopePreset[] {
  const read: ScopePreset = { id: "read", label: "Read only", scopes: ["read"], hint: "See projects, services, logs and metrics. Change nothing." };
  const deploy: ScopePreset = { id: "deploy", label: "Deploy", scopes: ["deploy", "read"], hint: "Read, plus deploy, redeploy, restart and roll back." };
  const custom: ScopePreset = { id: "custom", label: "Custom", scopes: [], hint: "Pick scopes one by one." };
  if (type === "dep") return [deploy, read];
  const full: ScopePreset = {
    id: "full",
    label: "Full access",
    scopes: [],
    hint: type === "pat" ? "Everything you may do. Use for your own CLI only." : "Everything you may do in the binding, except manage (members, protection, deletion).",
  };
  return [full, deploy, read, custom];
}

export const sameScopes = (a: readonly string[], b: readonly string[]) => a.length === b.length && [...a].sort().join() === [...b].sort().join();

/** Which preset a scope list is, or custom. */
export function presetOf(type: CreatableType | "fed", scopes: readonly string[] | null | undefined): ScopePreset["id"] {
  const s = scopes ?? [];
  if (!s.length || (s.length === 1 && s[0] === "*")) return type === "dep" ? "deploy" : "full";
  return scopePresets(type).find((p) => p.id !== "custom" && p.scopes.length && sameScopes(p.scopes, s))?.id ?? "custom";
}

/** The scopes a type may carry (deploy tokens: read and deploy only; never manage outside personal tokens). */
export function allowedScopes(type: CreatableType | "fed", all: ScopeInfo[]): ScopeInfo[] {
  return all.filter((s) => {
    if (s.scope === "*") return false;
    if (type === "dep") return ["read", "deploy", "environment:read", "environment:deploy"].includes(s.scope);
    if (type !== "pat" && s.scope === "manage") return false;
    return true;
  });
}

/** Short chip text for a scope ("environment:deploy" → "env:deploy"). */
export const scopeChip = (s: string) => (s === "*" ? "everything" : s.replace(/^environment:/, "env:").replace(/^project:/, "proj:"));

// ---------------------------------------------------------------- durations and presets

const UNIT_MS: Record<string, number> = { s: 1000, m: MIN, h: HOUR, d: DAY, w: 7 * DAY, y: 365 * DAY };

/** "30d" → ms; "0" → 0; garbage → null. */
export function parseDuration(s: string): number | null {
  const t = s.trim().toLowerCase();
  if (t === "0") return 0;
  const m = /^(\d+(?:\.\d+)?)\s*(s|m|h|d|w|y)$/.exec(t);
  return m ? Math.round(Number(m[1]) * UNIT_MS[m[2]!]!) : null;
}

/** A comma-separated preset list from a setting, in order, invalid entries skipped, duplicates dropped. */
export function parsePresets(s: string): number[] {
  const out: number[] = [];
  for (const part of s.split(",")) {
    const v = parseDuration(part);
    if (v !== null && !out.includes(v)) out.push(v);
  }
  return out;
}

/** ms → "30 days", "1 year", "15 minutes", "1 hour". */
export function humanDuration(ms: number): string {
  const units: [number, string][] = [
    [365 * DAY, "year"],
    [7 * DAY, "week"],
    [DAY, "day"],
    [HOUR, "hour"],
    [MIN, "minute"],
    [1000, "second"],
  ];
  if (ms <= 0) return "0 seconds";
  for (const [u, name] of units) {
    if (ms >= u && ms % u === 0) {
      const n = ms / u;
      return `${n} ${name}${n === 1 ? "" : "s"}`;
    }
  }
  for (const [u, name] of units) {
    if (ms >= u) {
      const n = Math.round((ms / u) * 10) / 10;
      return `${n} ${name}${n === 1 ? "" : "s"}`;
    }
  }
  return `${Math.round(ms / 1000)} seconds`;
}

/** ms → "7d", "1y", "15m", "1h", "Now" for chips. */
export function shortDuration(ms: number): string {
  if (ms === 0) return "Now";
  if (ms % (365 * DAY) === 0) return `${ms / (365 * DAY)}y`;
  if (ms % (7 * DAY) === 0 && ms >= 14 * DAY && ms % DAY !== 0) return `${ms / (7 * DAY)}w`;
  if (ms % DAY === 0) return `${ms / DAY}d`;
  if (ms % HOUR === 0) return `${ms / HOUR}h`;
  if (ms % MIN === 0) return `${ms / MIN}m`;
  return `${Math.round(ms / 1000)}s`;
}

/** The type's maximum lifetime in ms (0: unlimited / unknown). */
export const maxLifetime = (limits: TokenLimits | undefined, type: CreatableType | "fed") => (limits?.maxLifetimeSeconds[type] ?? 0) * 1000;

export interface Choice {
  ms: number;
  label: string;
  /** A reason when it can't be picked. */
  disabled?: string;
}

/** Expiry presets for a type: over-the-maximum ones disabled with the reason. */
export function expiryChoices(presets: number[], maxMs: number, type: CreatableType): Choice[] {
  return presets
    .filter((ms) => ms > 0)
    .map((ms) => ({
      ms,
      label: shortDuration(ms),
      disabled: maxMs && ms > maxMs ? `${TYPE_LABEL[type]} tokens live at most ${humanDuration(maxMs)} (tokens.${type === "pat" ? "personal" : type === "prj" ? "project" : "deploy"}.max_lifetime)` : undefined,
    }));
}

/** The default expiry: the setting, capped at the maximum. */
export function defaultExpiry(settingValue: string, maxMs: number): number {
  const v = parseDuration(settingValue) || 30 * DAY;
  return maxMs ? Math.min(v, maxMs) : v;
}

/** Grace choices: the presets plus the server default, capped at the maximum. */
export function graceChoices(presets: number[], limits: Pick<TokenLimits, "graceSeconds" | "maxGraceSeconds"> | undefined): Choice[] {
  const def = (limits?.graceSeconds ?? 3600) * 1000;
  const max = (limits?.maxGraceSeconds ?? 0) * 1000;
  const all = [...new Set([...presets, def])].sort((a, b) => a - b);
  return all.map((ms) => ({
    ms,
    label: shortDuration(ms),
    disabled: max && ms > max ? `The longest grace is ${humanDuration(max)} (tokens.rotate.max_grace)` : undefined,
  }));
}

/** TTL choices for federated tokens: the presets plus the server default, capped. */
export function ttlChoices(presets: number[], limits: TokenLimits | undefined): Choice[] {
  const def = (limits?.federatedTtlSeconds ?? 900) * 1000;
  const max = maxLifetime(limits, "fed");
  const all = [...new Set([...presets.filter((p) => p >= MIN), def])].sort((a, b) => a - b);
  return all.map((ms) => ({ ms, label: shortDuration(ms), disabled: max && ms > max ? `At most ${humanDuration(max)} (tokens.federated.max_ttl)` : undefined }));
}

/** Validates a custom expiry date (yyyy-mm-dd, end of that local day). Returns ms or a what/why/fix message. */
export function customExpiry(date: string, maxMs: number, type: CreatableType, now = Date.now()): { ms: number } | { error: string } {
  if (!date) return { error: "Pick a date." };
  const at = new Date(`${date}T23:59:00`).getTime();
  if (!Number.isFinite(at)) return { error: "That isn't a date. Use the picker or type yyyy-mm-dd." };
  if (at <= now) return { error: "That date has passed. Pick a day after today." };
  if (maxMs && at - now > maxMs) {
    const last = new Date(now + maxMs).toLocaleDateString(undefined, { dateStyle: "medium" });
    return { error: `Too far: ${TYPE_LABEL[type].toLowerCase()} tokens live at most ${humanDuration(maxMs)}. Pick ${last} or earlier.` };
  }
  return { ms: at - now };
}

/** yyyy-mm-dd for <input type=date> min/max. */
export const dateInput = (ms: number) => {
  const d = new Date(ms);
  return `${d.getFullYear()}-${String(d.getMonth() + 1).padStart(2, "0")}-${String(d.getDate()).padStart(2, "0")}`;
};

// ---------------------------------------------------------------- list filter

export type TokenFilter = "active" | "all" | "federated";

export function filterTokens(list: readonly Token[], filter: TokenFilter, query: string, showFederated: boolean, dir?: Directory, now = Date.now()): Token[] {
  const q = query.trim().toLowerCase();
  return list.filter((t) => {
    if (filter === "federated") {
      if (t.type !== "fed") return false;
    } else {
      if (t.type === "fed" && !showFederated) return false;
      if (filter === "active" && tokenState(t, now) !== "active") return false;
    }
    if (!q) return true;
    const hay = [t.name, t.hint, t.id, TYPE_LABEL[t.type], bindingLabel(t, dir), t.subject ?? "", ...(t.scopes ?? [])].join(" ").toLowerCase();
    return q.split(/\s+/).every((w) => hay.includes(w));
  });
}

export interface FedGroup {
  trustId: string;
  projectId?: string;
  tokens: Token[];
}

/** Federated tokens grouped by the trust rule that issued them, busiest rule first. */
export function groupFederated(list: readonly Token[]): FedGroup[] {
  const by = new Map<string, FedGroup>();
  for (const t of list) {
    const k = t.trustId ?? "";
    const g = by.get(k) ?? { trustId: k, projectId: t.projectId, tokens: [] };
    g.tokens.push(t);
    by.set(k, g);
  }
  return [...by.values()].sort((a, b) => b.tokens.length - a.tokens.length);
}

// ---------------------------------------------------------------- globs (core/tokens/trust.go)

/** Anchored, case-sensitive: * any run (including : and /), ? one character, the rest literal. */
export function globToRegExp(pattern: string): RegExp {
  let s = "^";
  for (const ch of pattern) {
    if (ch === "*") s += ".*";
    else if (ch === "?") s += ".";
    else s += ch.replace(/[.*+?^${}()|[\]\\/]/g, "\\$&");
  }
  return new RegExp(`${s}$`, "s");
}

export function globMatch(pattern: string, value: string): boolean {
  if (!pattern) return false;
  return globToRegExp(pattern).test(value);
}

/** The fixed text before the first wildcard. */
export const literalPrefix = (p: string) => {
  const i = p.search(/[*?]/);
  return i < 0 ? p : p.slice(0, i);
};

export const GITHUB_ISSUER = "https://token.actions.githubusercontent.com";
export const GITLAB_ISSUER = "https://gitlab.com";

/**
 * Mirrors core/tokens pins(): a rule must not accept every token its issuer
 * signs. Returns null when fine, else what/why/fix as one sentence.
 */
export function pinsProblem(issuer: string, subject: string, claims: Record<string, string>): string | null {
  if (issuer.replace(/\/+$/, "") === GITHUB_ISSUER) {
    const p = literalPrefix(subject);
    if (p.startsWith("repo:") && p.slice(5).includes("/")) return null;
    for (const k of ["repository", "job_workflow_ref", "workflow_ref"]) if (claims[k] && literalPrefix(claims[k]!).includes("/")) return null;
    for (const k of ["repository_id", "repository_owner", "repository_owner_id"]) if (claims[k] && literalPrefix(claims[k]!) === claims[k]) return null;
    return "This rule would accept tokens from every GitHub repository. Pin one: a claim repository = owner/name (the wizard does this), or a subject starting repo:owner/name:.";
  }
  if (literalPrefix(subject)) return null;
  if (Object.values(claims).some((v) => literalPrefix(v))) return null;
  return `This rule would accept every token ${issuer || "the issuer"} signs. Make the subject or a claim condition start with fixed text (not * or ?).`;
}

/** Client-side checks before saving a rule (the server repeats them). Field → message. */
export function trustProblems(input: TrustInput): Partial<Record<"name" | "issuer" | "subject" | "claims" | "pins", string>> {
  const out: Partial<Record<"name" | "issuer" | "subject" | "claims" | "pins", string>> = {};
  if (!input.name.trim()) out.name = "Give the rule a name, e.g. “GitHub deploys from main”.";
  const iss = input.issuer.trim();
  if (!iss) out.issuer = "Enter the issuer URL (the token's iss claim).";
  else if (!/^https:\/\/[^\s?#]+$/.test(iss)) out.issuer = "The issuer must be an https:// URL with no query or fragment, exactly the token's iss claim.";
  if (!input.subject.trim()) out.subject = "The subject pattern is empty; use * to match anything (with a pinned claim).";
  const claims = input.claims ?? {};
  const keys = Object.keys(claims);
  if (keys.length > 20) out.claims = "At most 20 claim conditions.";
  for (const k of keys) {
    if (!k.trim()) out.claims = "A claim condition has no claim name.";
    else if (["iss", "aud", "sub"].includes(k)) out.claims = `“${k}” has its own field above; set it there.`;
    else if (["exp", "nbf", "iat", "jti"].includes(k)) out.claims = `“${k}” is checked by Kild already (expiry and replay); remove the condition.`;
    else if (!claims[k]!.trim()) out.claims = `The condition for “${k}” is empty; use * to require only that the claim exists.`;
  }
  if (!out.issuer && !out.subject) {
    const p = pinsProblem(iss, input.subject.trim(), claims);
    if (p) out.pins = p;
  }
  return out;
}

// ---------------------------------------------------------------- evaluating claims (Trust.Evaluate)

export interface LocalCheck {
  condition: string;
  expected: string;
  actual: string;
  pass: boolean;
  detail?: string;
}

const claimStrings = (v: unknown): string[] => {
  if (v == null) return [];
  if (Array.isArray(v)) return v.flatMap(claimStrings);
  if (typeof v === "object") return [JSON.stringify(v)];
  return [String(v)];
};

/** The subject and claim conditions of a rule against claims (issuer/audience too when given). */
export function evaluate(rule: Pick<TrustInput, "subject" | "claims"> & { issuer?: string; audience?: string }, claims: Record<string, unknown>): { pass: boolean; checks: LocalCheck[] } {
  const checks: LocalCheck[] = [];
  if (rule.issuer !== undefined && "iss" in claims) {
    const iss = claimStrings(claims.iss).join(",");
    checks.push({ condition: "issuer", expected: rule.issuer, actual: iss, pass: iss === rule.issuer });
  }
  if (rule.audience !== undefined && "aud" in claims) {
    const aud = claimStrings(claims.aud);
    checks.push({ condition: "audience", expected: rule.audience, actual: aud.join(","), pass: aud.includes(rule.audience) });
  }
  const sub = claimStrings(claims.sub).join(",");
  checks.push({ condition: "subject", expected: rule.subject, actual: sub, pass: globMatch(rule.subject, sub) });
  for (const k of Object.keys(rule.claims ?? {}).sort()) {
    const want = rule.claims![k]!;
    const vals = claimStrings(claims[k]);
    checks.push({ condition: `claim:${k}`, expected: want, actual: vals.join(","), pass: vals.some((v) => globMatch(want, v)), detail: k in claims ? undefined : `the token has no ${k} claim` });
  }
  return { pass: checks.every((c) => c.pass), checks };
}

export const conditionLabel = (c: string) =>
  c.startsWith("claim:") ? c.slice(6) : ({ signature: "Signature", expiry: "Expiry", issuer: "Issuer", audience: "Audience", subject: "Subject", disabled: "Rule enabled" } as Record<string, string>)[c] ?? c;

// ---------------------------------------------------------------- GitHub Actions wizard

export type GhTrigger = "branch" | "tag" | "environment" | "pull_request";

export interface GhForm {
  repo: string;
  trigger: GhTrigger;
  /** Branch glob, tag glob or GitHub environment name (unused for pull requests). */
  value: string;
  ownerId: string;
}

export const GH_TRIGGER_DEFAULT: Record<GhTrigger, string> = { branch: "main", tag: "v*", environment: "production", pull_request: "" };

export const REPO_RE = /^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})\/[A-Za-z0-9._-]{1,100}$/;

/** Accepts "owner/name", "https://github.com/owner/name(.git)" and "git@github.com:owner/name.git". */
export function normalizeRepo(s: string): string {
  const t = s.trim();
  const m = /^(?:https?:\/\/github\.com\/|git@github\.com:)?([^/\s]+\/[^/\s]+?)(?:\.git)?\/?$/.exec(t);
  return m ? m[1]! : t;
}

export function ghFormProblems(f: GhForm): Partial<Record<"repo" | "value" | "ownerId", string>> {
  const out: Partial<Record<"repo" | "value" | "ownerId", string>> = {};
  const repo = normalizeRepo(f.repo);
  if (!repo) out.repo = "Enter the repository as owner/name, e.g. acme/shop.";
  else if (!REPO_RE.test(repo)) out.repo = "That isn't owner/name. Copy it from the repository's URL: github.com/owner/name.";
  if (f.trigger !== "pull_request" && !f.value.trim())
    out.value = f.trigger === "branch" ? "Enter a branch, or a pattern like release/*." : f.trigger === "tag" ? "Enter a tag pattern like v*." : "Enter the GitHub environment's name.";
  if (f.trigger === "environment" && /[:*?]/.test(f.value)) out.value = "GitHub environment names are matched exactly here; remove : * ?";
  if (f.ownerId.trim() && !/^\d+$/.test(f.ownerId.trim())) out.ownerId = "The owner id is a number. Find it with: gh api users/OWNER --jq .id";
  return out;
}

/** The subject for a trigger. The repository is pinned with a claim instead, so new `repo:owner@id/name@id` subjects match too. */
export function ghSubject(f: Pick<GhForm, "trigger" | "value">): string {
  const v = f.value.trim();
  switch (f.trigger) {
    case "branch":
      return `repo:*:ref:refs/heads/${v || "*"}`;
    case "tag":
      return `repo:*:ref:refs/tags/${v || "*"}`;
    case "environment":
      return `repo:*:environment:${v || "*"}`;
    case "pull_request":
      return "repo:*:pull_request";
  }
}

export function ghClaims(f: Pick<GhForm, "repo" | "ownerId">): Record<string, string> {
  const c: Record<string, string> = {};
  const repo = normalizeRepo(f.repo);
  if (repo) c.repository = repo;
  if (f.ownerId.trim()) c.repository_owner_id = f.ownerId.trim();
  return c;
}

export function ghName(f: GhForm): string {
  const repo = normalizeRepo(f.repo) || "GitHub";
  const what = f.trigger === "branch" ? f.value || "any branch" : f.trigger === "tag" ? `tags ${f.value || "*"}` : f.trigger === "environment" ? `env ${f.value || "*"}` : "pull requests";
  return `${repo} · ${what}`;
}

/** Reads a saved rule back into the wizard's GitHub form, or null when it isn't one the wizard could have made. */
export function ghFormOf(t: Pick<Trust, "issuer" | "subject" | "claims">): GhForm | null {
  if (t.issuer.replace(/\/+$/, "") !== GITHUB_ISSUER) return null;
  const claims = t.claims ?? {};
  const keys = Object.keys(claims).filter((k) => k !== "repository" && k !== "repository_owner_id");
  if (keys.length || !claims.repository) return null;
  const m = /^repo:\*:(?:ref:refs\/heads\/(.+)|ref:refs\/tags\/(.+)|environment:(.+)|(pull_request))$/.exec(t.subject);
  if (!m) return null;
  const trigger: GhTrigger = m[1] ? "branch" : m[2] ? "tag" : m[3] ? "environment" : "pull_request";
  return { repo: claims.repository, trigger, value: m[1] ?? m[2] ?? m[3] ?? "", ownerId: claims.repository_owner_id ?? "" };
}

/** Turns a glob into a plausible concrete value for an example ("release/*" → "release/next"). */
const sample = (glob: string, fill = "next") => glob.replace(/\*/g, fill).replace(/\?/g, "1");

export interface Example {
  label: string;
  sub: string;
  claims: Record<string, string>;
}

/**
 * Example GitHub subjects for the live preview: the one the rule is meant for,
 * near misses (other branches, tags, PRs, environments, another repository)
 * and the immutable `repo:owner@id/name@id` form repositories made after
 * 2026-07-15 send.
 */
export function ghExamples(f: GhForm): Example[] {
  const repo = REPO_RE.test(normalizeRepo(f.repo)) ? normalizeRepo(f.repo) : "acme/shop";
  const [owner, name] = repo.split("/") as [string, string];
  const ownerId = f.ownerId.trim() || "1234567";
  const claims = (r = repo) => ({ repository: r, repository_owner_id: ownerId });
  const v = f.value.trim();
  const branch = f.trigger === "branch" && v ? sample(v) : "main";
  const out: Example[] = [];
  const add = (label: string, rest: string, r = repo, immutable = false) => {
    const [o, n] = r.split("/") as [string, string];
    const path = immutable ? `${o}@${ownerId}/${n}@98765432` : `${o}/${n}`;
    if (!out.some((e) => e.sub === `repo:${path}:${rest}` && e.claims.repository === r)) out.push({ label, sub: `repo:${path}:${rest}`, claims: claims(r) });
  };
  add(`Push to ${branch}`, `ref:refs/heads/${branch}`);
  if (f.trigger === "branch") add("Push to another branch", `ref:refs/heads/${branch === "feature/login" ? "dev" : "feature/login"}`);
  else add("Push to main", "ref:refs/heads/main");
  add(f.trigger === "tag" && v ? `Tag ${sample(v, "1.2.0")}` : "Tag v1.2.0", `ref:refs/tags/${f.trigger === "tag" && v ? sample(v, "1.2.0") : "v1.2.0"}`);
  add(f.trigger === "environment" && v ? `Job in environment ${v}` : "Job in environment production", `environment:${f.trigger === "environment" && v ? v : "production"}`);
  add("Pull request", "pull_request");
  const own = f.trigger === "branch" ? `ref:refs/heads/${branch}` : f.trigger === "tag" ? `ref:refs/tags/${v ? sample(v, "1.2.0") : "v1.2.0"}` : f.trigger === "environment" ? `environment:${v || "production"}` : "pull_request";
  add("New repository id format", own, repo, true);
  add(`Another repository (${owner}/${name === "other" ? "fork" : "other"})`, own, `${owner}/${name === "other" ? "fork" : "other"}`);
  return out;
}

/** Why an example fails, in words: "subject is …", "repository is …". */
export function failReason(checks: LocalCheck[]): string | undefined {
  const c = checks.find((x) => !x.pass);
  if (!c) return undefined;
  if (c.condition === "subject") return "subject doesn't match";
  return `${conditionLabel(c.condition)} is ${c.actual || "missing"}`;
}

// ---------------------------------------------------------------- snippets

const yamlStr = (s: string) => (/^[\w./@-]+$/.test(s) ? s : JSON.stringify(s));

/** The GitHub Actions workflow for a rule. */
export function workflowYaml(o: { url: string; trustId: string; audience: string; form?: GhForm | null; install: string }): string {
  const f = o.form;
  let on = "  push:\n    branches: [main]";
  if (f?.trigger === "branch") on = `  push:\n    branches: [${yamlStr(f.value || "main")}]`;
  if (f?.trigger === "tag") on = `  push:\n    tags: [${yamlStr(f.value || "v*")}]`;
  if (f?.trigger === "pull_request") on = "  pull_request:";
  const env = f?.trigger === "environment" ? `    environment: ${yamlStr(f.value || "production")}\n` : "";
  return `# .github/workflows/kild.yml
name: Deploy to Kild
on:
${on}

permissions:
  id-token: write # lets the job ask GitHub for an OIDC token
  contents: read

jobs:
  deploy:
    runs-on: ubuntu-latest
${env}    env:
      KILD_URL: ${o.url}
      KILD_TRUST_ID: ${o.trustId}
      KILD_AUDIENCE: ${yamlStr(o.audience)}
    steps:
      - uses: actions/checkout@v4
      - name: Install the kild CLI
        env:
          GH_TOKEN: \${{ github.token }}
        run: ${o.install}
      # Every kild command exchanges the GitHub token for a short-lived Kild
      # token on its own (KILD_URL + KILD_TRUST_ID). To reuse one token in
      # later steps instead: kild auth exchange --github-env
      - run: kild up --yes
`;
}

export function shellSnippet(secret: string, url: string) {
  return `export KILD_URL=${url}\nexport KILD_TOKEN=${secret}\nkild status`;
}

export function curlSnippet(secret: string, url: string) {
  return `curl -H "Authorization: Bearer ${secret}" \\\n  ${url}/v1/me`;
}

export function ghSecretSnippet(secret: string) {
  return `gh secret set KILD_TOKEN --body '${secret}'`;
}

// ---------------------------------------------------------------- test box input

export type TestPaste = { kind: "empty" } | { kind: "jwt"; token: string; claims: Record<string, unknown> } | { kind: "claims"; claims: Record<string, unknown> } | { kind: "bad"; error: string };

function b64urlJson(part: string): unknown {
  const b64 = part.replace(/-/g, "+").replace(/_/g, "/").padEnd(Math.ceil(part.length / 4) * 4, "=");
  const bin = atob(b64);
  const bytes = Uint8Array.from(bin, (c) => c.charCodeAt(0));
  return JSON.parse(new TextDecoder().decode(bytes));
}

/** A pasted JWT (header.payload.signature) or claims JSON; decoded locally, nothing is sent until Test. */
export function parsePaste(text: string): TestPaste {
  const t = text.trim();
  if (!t) return { kind: "empty" };
  if (t.startsWith("{")) {
    try {
      const v = JSON.parse(t) as unknown;
      if (!v || typeof v !== "object" || Array.isArray(v)) return { kind: "bad", error: "The JSON must be an object of claims, like {\"sub\": \"repo:acme/shop:ref:refs/heads/main\"}." };
      return { kind: "claims", claims: v as Record<string, unknown> };
    } catch (e) {
      return { kind: "bad", error: `That isn't valid JSON (${e instanceof Error ? e.message : "parse error"}). Paste the claims object or the whole token.` };
    }
  }
  const parts = t.split(".");
  if (parts.length !== 3) return { kind: "bad", error: "That isn't a JWT (three base64url parts separated by dots) or a JSON object. In a workflow, print the token's claims with: echo $TOKEN | cut -d. -f2 | base64 -d" };
  try {
    const claims = b64urlJson(parts[1]!);
    if (!claims || typeof claims !== "object") throw new Error("payload is not an object");
    return { kind: "jwt", token: t, claims: claims as Record<string, unknown> };
  } catch {
    return { kind: "bad", error: "The token's middle part didn't decode to JSON. Check that it was copied whole (no line breaks or quotes)." };
  }
}

/** Sample claims for the test box placeholder button. */
export function sampleClaims(f: GhForm | null, audience: string): Record<string, unknown> {
  const repo = f && REPO_RE.test(normalizeRepo(f.repo)) ? normalizeRepo(f.repo) : "acme/shop";
  const sub = f ? ghExamples(f)[0]!.sub : `repo:${repo}:ref:refs/heads/main`;
  const now = Math.floor(Date.now() / 1000);
  return {
    iss: GITHUB_ISSUER,
    aud: audience,
    sub,
    repository: repo,
    repository_owner: repo.split("/")[0],
    repository_owner_id: f?.ownerId.trim() || "1234567",
    ref: f?.trigger === "tag" ? `refs/tags/${sample(f.value || "v1", "1.2.0")}` : `refs/heads/${f?.trigger === "branch" ? sample(f.value || "main") : "main"}`,
    event_name: f?.trigger === "pull_request" ? "pull_request" : "push",
    ...(f?.trigger === "environment" ? { environment: f.value || "production" } : {}),
    iat: now,
    exp: now + 300,
  };
}
