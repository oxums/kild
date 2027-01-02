// AI providers for Settings → AI (core/api/ops_ai_providers.go): every ai/*
// component instance with its health, models and effort levels, what the
// assistant and coding tasks resolve to at a scope, your own per-provider key,
// and this month's token usage. Adding, configuring and removing providers is
// the components API (api.createComponent…). ?mock=1 uses ./mock.ts.
// shortcut: hand-written fetch while gen/openapi lags the server; swap for sdk.gen calls after `just gen`.
import type { Icon } from "@/api/types";
import { call } from "@/components/api";
import { backendOf } from "@/traces/http";

export interface AIModel {
  id: string;
  name: string;
  contextTokens: number;
  maxOutputTokens: number;
  default: boolean;
  /** Lowest first; empty: this model has no effort setting; absent (older servers): the provider's levels apply. */
  effortLevels?: string[];
  /** Short and muted in the picker: "$3/M in · $15/M out", "free", "preview", "deprecated". */
  note?: string;
}

export interface AIProvider {
  id: string;
  name: string;
  /** "ai/openai", "ai/openrouter", "ai/anthropic", "ai/gemini", drop-ins… */
  component: string;
  /** The provider kind: openai, openrouter, anthropic, gemini, fake. */
  type: string;
  /** The component's display name, e.g. "OpenAI". */
  displayName: string;
  /** The component's icon: "svgl:<slug>" or a Lucide name. */
  icon?: string;
  /** The icon set on this instance; shown instead of icon. */
  customIcon?: Icon;
  enabled: boolean;
  isDefault: boolean;
  state: string;
  stateMessage?: string;
  /** Admins only. */
  baseUrl?: string;
  available: boolean;
  /** Why it can't answer, and the fix. */
  problem?: string;
  /** A test wakes it up: only when somebody asks. */
  testWakes?: boolean;
  defaultModel?: string;
  models: AIModel[];
  /** The models came from the provider's API (else the configured or built-in list). */
  modelsLive: boolean;
  /** The default model's levels, lowest first; empty: no effort control. Used for a model the list doesn't have. */
  effortLevels: string[];
  defaultEffort?: string;
  promptCaching: boolean;
  /** You stored a key of your own for it. */
  ownKey: boolean;
  /** Admins only: how many people stored their own key for it (deleted with it). */
  ownKeyCount?: number;
}

/** What a scope resolves to. */
export interface AISelection {
  provider?: string;
  model?: string;
  effort?: string;
  problem?: string;
}

/** Where the models' price notes come from (models.dev by default, D120). */
export interface AIPriceStatus {
  /** The catalog URL in use (ai.prices.url before the first fetch). */
  source: string;
  /** ISO time; absent: never fetched, so no price notes yet. */
  fetchedAt?: string;
  providers: number;
  models: number;
  /** A fetch is running now. */
  fetching: boolean;
  /** Why the last fetch failed, and the fix; prices fetched before stay in use. */
  error?: string;
  failedAt?: string;
}

export interface AIProviders {
  items: AIProvider[];
  assistant: AISelection;
  coding: AISelection;
  canManage: boolean;
  /** Absent from older servers. */
  prices?: AIPriceStatus;
}

export interface AITestResult {
  ok: boolean;
  message: string;
  latencyMs: number;
  provider: AIProvider;
}

export interface AIUsage {
  inputTokens: number;
  outputTokens: number;
  cacheReadTokens: number;
  turns: number;
  /** "2026-12". */
  month: string;
}

export interface AIStatus {
  monthlyTokenLimit: number;
  usage?: AIUsage;
  problem?: string;
}

export interface AIScope {
  workspaceId?: string;
  projectId?: string;
  environmentId?: string;
}

export interface AiApi {
  providers(scope: AIScope): Promise<AIProviders>;
  /** Asks the provider's API now (lists models; checks key and base URL), with your own key if you set one. */
  test(id: string): Promise<AITestResult>;
  /** Stores your key sealed, then checks it (ok false: stored, but the check failed). */
  setKey(id: string, key: string): Promise<AITestResult>;
  removeKey(id: string): Promise<void>;
  status(scope: AIScope): Promise<AIStatus>;
  /** Admins: fetches the price catalog (ai.prices.url) now. A failed fetch comes back with `error`, not as a throw. */
  refreshPrices(): Promise<AIPriceStatus>;
}

const qs = (scope: AIScope) => {
  const p = new URLSearchParams(Object.entries(scope).filter((e): e is [string, string] => !!e[1]));
  const t = p.toString();
  return t ? `?${t}` : "";
};
const enc = encodeURIComponent;

const live: AiApi = {
  providers: async (scope) => {
    const r = await call<AIProviders>("GET", `/v1/ai/providers${qs(scope)}`);
    return { ...r, items: r.items ?? [] };
  },
  test: (id) => call("POST", `/v1/ai/providers/${enc(id)}/test`),
  setKey: (id, key) => call("PUT", `/v1/ai/providers/${enc(id)}/key`, { key }),
  removeKey: (id) => call("DELETE", `/v1/ai/providers/${enc(id)}/key`),
  status: (scope) => call("GET", `/v1/ai/status${qs(scope)}`),
  refreshPrices: () => call("POST", "/v1/ai/prices/refresh"),
};

const b = backendOf<AiApi>(live, () => import("./mock").then((m) => m.mockAiApi()));
/** Use this, never `live` or the mock directly. */
export const aiApi = b.api;
/** Tests: replace the backend. */
export const setAiApi = b.setOverride;

export const aiKeys = {
  all: ["ai"] as const,
  providers: (scope: AIScope) => ["ai", "providers", scope] as const,
  health: (id: string) => ["ai", "health", id] as const,
  status: (scope: AIScope) => ["ai", "status", scope] as const,
};
