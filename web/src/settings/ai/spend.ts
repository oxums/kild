// AI spend for Settings → AI (core/api/ops_ai_spend.go): this month's tokens and
// dollars against the workspace, per-user and per-provider limits, and the
// per-model prices that turn tokens into dollars. Money is integer micro-dollars
// (µ$) everywhere; prices are µ$ per million tokens; a limit of 0 means none.
// ?mock=1 uses ./spend-mock.ts.
// shortcut: hand-written fetch while gen/openapi lags the server; swap for sdk.gen calls after `just gen`.
import { call } from "@/components/api";
import { backendOf } from "@/traces/http";
import { formatHuman, parseHuman } from "../number-format";

export interface AIAmount {
  tokens: number;
  costMicros: number;
  /** Tokens on models with no price: their cost is unknown, so they count as tokens only. */
  unpricedTokens: number;
}
/** 0: no limit. */
export interface AILimit {
  tokens: number;
  usdMicros: number;
}
export interface AISpendLine {
  used: AIAmount;
  limit: AILimit;
}
export interface AISpendUser {
  userId: string;
  name: string;
  email?: string;
  /** On the workspace's keys. */
  used: AIAmount;
  /** On their own keys (counts against their limit only when ownKeyCounts). */
  own: AIAmount;
  /** In effect: the override, else the workspace default. */
  limit: AILimit;
  /** Set by a workspace admin; absent: the default applies. */
  override?: AILimit;
}
export interface AISpendProvider {
  id: string;
  name: string;
  component: string;
  /** Instance-wide this month, on the shared keys. */
  used: AIAmount;
  limit: AILimit;
  /** False: no model of it has a price, so only tokens count. */
  priced: boolean;
}
export interface AISpend {
  /** "2026-12" (UTC). */
  month: string;
  /** ISO: the first instant of next month, UTC. */
  resetsAt: string;
  canManageWorkspace: boolean;
  canManageProviders: boolean;
  ownKeyCounts: boolean;
  notifyPercent: number;
  workspace: AISpendLine;
  me: AISpendUser;
  /** Managers: everyone with usage or an override, most cost first. Others: []. */
  users: AISpendUser[];
  providers: AISpendProvider[];
}
/** µ$ per million tokens. */
export interface AIPrice {
  input: number;
  output: number;
  cacheWrite: number;
  cacheRead: number;
}
export type AIPriceSource = "override" | "models.dev" | "built-in" | "none";
export interface AIPriceRow {
  model: string;
  name?: string;
  /** In effect; absent: unpriced (tokens only). */
  price?: AIPrice;
  /** Without the override; absent: none. */
  default?: AIPrice;
  source: AIPriceSource;
}
export interface AIProviderBudget {
  limit: AILimit;
  prices: AIPriceRow[];
}
export interface AIBudgetInput {
  limit: AILimit;
  /** The whole override map; {} removes every override. */
  prices: Record<string, AIPrice>;
}

export interface SpendApi {
  spend(workspaceId: string): Promise<AISpend>;
  setUserLimit(workspaceId: string, userId: string, limit: AILimit): Promise<AISpendUser>;
  removeUserLimit(workspaceId: string, userId: string): Promise<void>;
  budget(providerId: string): Promise<AIProviderBudget>;
  setBudget(providerId: string, body: AIBudgetInput): Promise<AIProviderBudget>;
}

const enc = encodeURIComponent;
const live: SpendApi = {
  spend: async (ws) => {
    const r = await call<AISpend>("GET", `/v1/ai/spend?workspaceId=${enc(ws)}`);
    return { ...r, users: r.users ?? [], providers: r.providers ?? [] };
  },
  setUserLimit: (ws, user, limit) => call("PUT", `/v1/ai/spend/users/${enc(user)}?workspaceId=${enc(ws)}`, limit),
  removeUserLimit: (ws, user) => call("DELETE", `/v1/ai/spend/users/${enc(user)}?workspaceId=${enc(ws)}`),
  budget: async (id) => {
    const r = await call<AIProviderBudget>("GET", `/v1/ai/providers/${enc(id)}/budget`);
    return { ...r, prices: r.prices ?? [] };
  },
  setBudget: (id, body) => call("PUT", `/v1/ai/providers/${enc(id)}/budget`, body),
};

const backend = backendOf<SpendApi>(live, () => import("./spend-mock").then((m) => m.mockSpendApi()));
/** Use this, never `live` or the mock directly. */
export const spendApi = backend.api;
/** Tests: replace the backend. */
export const setSpendApi = backend.setOverride;

/** Under ["ai"], so refreshAi refreshes them too. */
export const spendKeys = {
  all: ["ai", "spend"] as const,
  spend: (ws: string) => ["ai", "spend", ws] as const,
  budget: (id: string) => ["ai", "budget", id] as const,
};

// ---- pure helpers ----

export const NO_LIMIT: AILimit = { tokens: 0, usdMicros: 0 };
export const ZERO: AIAmount = { tokens: 0, costMicros: 0, unpricedTokens: 0 };
export const hasLimit = (l: AILimit | undefined) => !!l && (l.tokens > 0 || l.usdMicros > 0);
export const addAmount = (a: AIAmount, b: AIAmount): AIAmount => ({ tokens: a.tokens + b.tokens, costMicros: a.costMicros + b.costMicros, unpricedTokens: a.unpricedTokens + b.unpricedTokens });

const trim = (v: number) => (v >= 100 ? String(Math.round(v)) : String(+v.toFixed(1)));

/** µ$ → "$4.02"; tiny amounts keep two significant digits ("$0.0031"); large ones abbreviate ("$1.2K", "$3.4M"). */
export function formatUsd(micros: number): string {
  if (!Number.isFinite(micros)) return "";
  const sign = micros < 0 ? "-" : "";
  const usd = Math.abs(micros) / 1e6;
  if (usd === 0) return "$0";
  if (usd < 0.01) return `${sign}$${String(Number(usd.toPrecision(2)))}`;
  if (usd < 1000) return `${sign}$${usd.toFixed(2)}`;
  if (usd < 1e6) return `${sign}$${trim(usd / 1e3)}K`;
  return `${sign}$${trim(usd / 1e6)}M`;
}

/** "1.2M tokens". */
export const formatTokens = (n: number) => `${formatHuman(n, "tokens")} tokens`;

/** "5", "$5.50", "5,000" → µ$; "" → 0 (none); undefined when it isn't an amount. */
export function parseUsd(text: string): number | undefined {
  const t = text.replace(/[$,\s]/g, "");
  if (!t) return 0;
  if (!/^\d*\.?\d+$|^\d+\.$/.test(t)) return undefined;
  return Math.round(Number(t) * 1e6);
}

/** µ$ → the plain dollar figure an input shows ("5.5"); 0 → "". */
export const usdInput = (micros: number) => (micros ? String(+(micros / 1e6).toFixed(6)) : "");

/** "16k", "2M", "" (none: 0) → tokens; undefined when it isn't a number. */
export const parseTokens = (text: string): number | undefined => (text.trim() ? parseHuman(text, "tokens") : 0);

export type Tone = "accent" | "warning" | "danger";

/** danger at 100%, warning from notifyPercent (0: never), accent below. */
export function toneOf(frac: number, notifyPercent: number): Tone {
  if (frac >= 1) return "danger";
  if (notifyPercent > 0 && frac * 100 >= notifyPercent) return "warning";
  return "accent";
}

export interface Gauge {
  /** Share of the nearest limit used (may pass 1); 0 without a limit. */
  frac: number;
  /** The bar's fill, 0..1. */
  bar: number;
  hasLimit: boolean;
  /** Dollars shown (else tokens). */
  usd: boolean;
  tone: Tone;
  /** "$4.02" or "1.2M tokens". */
  used: string;
  /** "of $5.00", "of 5M tokens" or "no limit". */
  of: string;
}

/**
 * Where a line stands. With a token and a dollar limit, whichever is closer
 * wins (it stops requests first). Dollars count only when priced; with no
 * limit, dollars show once anything is priced.
 */
export function gaugeOf(line: AISpendLine, notifyPercent: number, priced = true): Gauge {
  const { used, limit } = line;
  const t = limit.tokens > 0 ? used.tokens / limit.tokens : -1;
  const d = priced && limit.usdMicros > 0 ? used.costMicros / limit.usdMicros : -1;
  const limited = t >= 0 || d >= 0;
  const usd = limited ? d >= 0 && d >= t : priced && (used.costMicros > 0 || used.tokens === 0);
  const frac = Math.max(t, d, 0);
  return {
    frac,
    bar: Math.min(1, frac),
    hasLimit: limited,
    usd,
    tone: limited ? toneOf(frac, notifyPercent) : "accent",
    used: usd ? formatUsd(used.costMicros) : formatTokens(used.tokens),
    of: usd ? (d >= 0 ? `of ${formatUsd(limit.usdMicros)}` : "no limit") : t >= 0 ? `of ${formatTokens(limit.tokens)}` : "no limit",
  };
}

/** "$5.00 · 2M tokens", "$5.00", "2M tokens" or "No limit". */
export function limitText(l: AILimit | undefined): string {
  if (!hasLimit(l)) return "No limit";
  return [l!.usdMicros > 0 && formatUsd(l!.usdMicros), l!.tokens > 0 && formatTokens(l!.tokens)].filter(Boolean).join(" · ");
}

/** "Resets Jan 1 (UTC)". */
export function resetText(resetsAt: string, locale?: string): string {
  const d = new Date(resetsAt);
  if (Number.isNaN(d.getTime())) return "";
  return `Resets ${d.toLocaleDateString(locale, { month: "short", day: "numeric", timeZone: "UTC" })} (UTC)`;
}

// ---- prices ----

export const PRICE_FIELDS = ["input", "output", "cacheWrite", "cacheRead"] as const;
export type PriceField = (typeof PRICE_FIELDS)[number];

/** One editable row of the prices table: dollars per million tokens as typed. */
export interface PriceDraft {
  model: string;
  name?: string;
  default?: AIPrice;
  source: AIPriceSource;
  fields: Record<PriceField, string>;
}

export const draftOf = (r: AIPriceRow): PriceDraft => ({
  model: r.model,
  name: r.name,
  default: r.default,
  source: r.source,
  fields: fieldsOf(r.price),
});

export const fieldsOf = (p: AIPrice | undefined): Record<PriceField, string> => ({
  input: p ? usdInput(p.input) : "",
  output: p ? usdInput(p.output) : "",
  cacheWrite: p ? usdInput(p.cacheWrite) : "",
  cacheRead: p ? usdInput(p.cacheRead) : "",
});

/**
 * The price a draft means. An empty field takes the default's value (0 without
 * one); every field empty is the default itself, or unpriced without one.
 * undefined also when a field isn't a number.
 */
export function priceOf(d: PriceDraft): AIPrice | undefined {
  if (PRICE_FIELDS.every((f) => !d.fields[f].trim())) return d.default;
  const out = {} as AIPrice;
  for (const f of PRICE_FIELDS) {
    const t = d.fields[f].trim();
    const v = t ? parseUsd(t) : (d.default?.[f] ?? 0);
    if (v === undefined) return undefined;
    out[f] = v;
  }
  return out;
}

export const samePrice = (a: AIPrice | undefined, b: AIPrice | undefined) => (!a || !b ? a === b : PRICE_FIELDS.every((f) => a[f] === b[f]));

/** The first field of a draft that isn't a dollar amount, if any. */
export const badField = (d: PriceDraft): PriceField | undefined => PRICE_FIELDS.find((f) => parseUsd(d.fields[f]) === undefined);

/** The override map to save: rows priced differently from their default, or priced with no default. */
export function overridesOf(drafts: readonly PriceDraft[]): Record<string, AIPrice> {
  const out: Record<string, AIPrice> = {};
  for (const d of drafts) {
    const p = priceOf(d);
    if (p && !samePrice(p, d.default)) out[d.model] = p;
  }
  return out;
}

/** The overrides a budget holds now (to keep them when only the limit changes). */
export function currentOverrides(rows: readonly AIPriceRow[]): Record<string, AIPrice> {
  return Object.fromEntries(rows.filter((r) => r.source === "override" && r.price).map((r) => [r.model, r.price!]));
}
