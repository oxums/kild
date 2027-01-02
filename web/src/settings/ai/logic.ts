// Pure pieces of Settings → AI: which provider a setting resolves to, the
// picker options, the order of the Add provider tiles, names like "OpenAI 2",
// and which config fields of a provider component hold the base URL, key and model.
import type { ComponentCatalogItem, JsonSchema } from "@/api/types";
import { ago } from "@/lib/format";
import type { AIModel, AIPriceStatus, AIProvider } from "./api";

/** The built-in provider types, in the order Add provider shows them. */
export const PROVIDER_TYPES = ["ai/openai", "ai/openrouter", "ai/anthropic", "ai/gemini"] as const;
/** Test-only types that Add provider leaves out. */
const HIDDEN = new Set(["ai/fake"]);

/** "OpenAI", then "OpenAI 2", "OpenAI 3"… whichever is free (case-insensitive). */
export function nextName(base: string, taken: readonly string[]): string {
  const used = new Set(taken.map((t) => t.trim().toLowerCase()));
  if (!used.has(base.toLowerCase())) return base;
  for (let i = 2; ; i++) if (!used.has(`${base} ${i}`.toLowerCase())) return `${base} ${i}`;
}

/** The instance "" (no setting) means: the default ai instance when it is on, else the only one that is on. */
export function defaultProvider(items: readonly AIProvider[]): AIProvider | undefined {
  const on = items.filter((p) => p.enabled);
  return on.find((p) => p.isDefault) ?? (on.length === 1 ? on[0] : undefined);
}

/** The provider a setting value picks: its id, or the default for "". */
export function pickProvider(items: readonly AIProvider[], id: string | undefined): AIProvider | undefined {
  return id ? items.find((p) => p.id === id) : defaultProvider(items);
}

/** Default first, then the ones that are on, then by name. */
export function sortProviders(items: readonly AIProvider[]): AIProvider[] {
  return [...items].sort((a, b) => Number(b.isDefault) - Number(a.isDefault) || Number(b.enabled) - Number(a.enabled) || a.name.localeCompare(b.name));
}

/** Why a provider can't be picked usefully, or undefined when it can. */
export function unavailableReason(p: AIProvider): string | undefined {
  if (!p.enabled) return "Turned off";
  if (!p.available) return p.problem || "Not answering";
  return undefined;
}

export interface Option {
  value: string;
  label: string;
  description?: string;
  badge?: string;
  badgeTone?: "accent" | "warn" | "neutral";
  disabled?: boolean;
  provider?: AIProvider;
}

/**
 * Provider picker: the inherited choice first ("Default (OpenAI)" or, for coding,
 * "Same as assistant (OpenAI)"), then every instance; ones that are off can't be
 * picked and say why. A value no instance has any more stays visible as missing.
 */
export function providerOptions(items: readonly AIProvider[], value: string, inherit: { label: string; provider?: AIProvider }): Option[] {
  const out: Option[] = [
    {
      value: "",
      label: inherit.provider ? `${inherit.label} (${inherit.provider.name})` : inherit.label,
      description: inherit.provider ? undefined : "No provider is on yet",
      provider: inherit.provider,
    },
  ];
  for (const p of sortProviders(items)) {
    const why = unavailableReason(p);
    out.push({
      value: p.id,
      label: p.name,
      description: [p.displayName, why ?? (p.models.length ? `${p.models.length} models` : undefined)].filter(Boolean).join(" · "),
      badge: p.isDefault ? "default" : !p.enabled ? "off" : !p.available ? "failing" : undefined,
      badgeTone: p.isDefault ? "accent" : "warn",
      disabled: !p.enabled && p.id !== value,
      provider: p,
    });
  }
  if (value && !items.some((p) => p.id === value)) out.push({ value, label: `Missing: ${value}`, description: "Removed or renamed. Pick another provider.", badge: "missing", badgeTone: "warn" });
  return out;
}

/** The provider's default model first, then by name. */
export function sortModels(models: readonly AIModel[]): AIModel[] {
  return [...models].sort((a, b) => Number(b.default) - Number(a.default) || (a.name || a.id).localeCompare(b.name || b.id));
}

/** Matches typed text against a model's id and name (every word must match). */
export function matchModel(m: AIModel, text: string): boolean {
  const hay = `${m.id} ${m.name}`.toLowerCase();
  return text
    .toLowerCase()
    .split(/\s+/)
    .filter(Boolean)
    .every((w) => hay.includes(w));
}

/** The model a scope asks: the one picked (or inherited), else the provider's default; undefined when the provider doesn't list it. */
export function selectedModel(p: AIProvider | undefined, model: string): AIModel | undefined {
  const id = model || p?.defaultModel;
  return id ? p?.models.find((m) => m.id === id) : undefined;
}

/** Effort levels of the model a scope asks (lowest first; empty: it has none). A model the list doesn't have, or one without per-model levels, uses the provider's. */
export function modelEffortLevels(p: AIProvider | undefined, model: string): string[] {
  return selectedModel(p, model)?.effortLevels ?? p?.effortLevels ?? [];
}

/** Effort choices: the inherited one first, then the levels (a stored value they don't list stays). */
export function effortOptions(levelsIn: readonly string[], value: string, inheritLabel: string): { value: string; label: string }[] {
  const levels = [...levelsIn];
  if (value && !levels.includes(value)) levels.push(value);
  return [{ value: "", label: inheritLabel }, ...levels.map((l) => ({ value: l, label: l.charAt(0).toUpperCase() + l.slice(1) }))];
}

/** Add provider tiles: the four built-ins in order, then drop-in ai/* types; test-only ones are left out. */
export function orderCatalog(items: readonly ComponentCatalogItem[]): ComponentCatalogItem[] {
  const ai = items.filter((c) => c.component.startsWith("ai/") && !HIDDEN.has(c.component));
  const rank = (c: ComponentCatalogItem) => {
    const i = (PROVIDER_TYPES as readonly string[]).indexOf(c.component);
    return i < 0 ? PROVIDER_TYPES.length : i;
  };
  return ai.sort((a, b) => rank(a) - rank(b) || a.displayName.localeCompare(b.displayName));
}

export interface ProviderFields {
  baseUrl?: string;
  key?: string;
  model?: string;
}

/** Which config fields of a provider's schema hold the base URL, the API key and the default model. */
export function fieldsOf(schema: JsonSchema): ProviderFields {
  const props = Object.entries(schema.properties ?? {});
  return {
    baseUrl: props.find(([k]) => /^(base|api)_?url$|^endpoint$/i.test(k))?.[0],
    key: (props.find(([, s]) => s["x-secret"] && /key|token/i.test(s.title ?? "")) ?? props.find(([k, s]) => s["x-secret"] || /^api_?key$/i.test(k)))?.[0],
    model: props.find(([k]) => /^(default_?)?model$/i.test(k))?.[0],
  };
}

/** "https://api.openai.com/v1" → "api.openai.com"; anything unparsable as typed. kild:// holds only ids. */
export function hostOf(url: string | undefined): string | undefined {
  if (!url) return undefined;
  try {
    const u = new URL(url);
    if (u.protocol === "kild:") return "a service on Kild";
    return u.port ? `${u.hostname}:${u.port}` : u.hostname;
  } catch {
    return url;
  }
}

/** The provider type of a component id: "ai/openai" → "openai". */
export const typeOf = (component: string) => component.split("/")[1] ?? component;

/** Base URL presets per provider type. OpenAI's cover OpenAI-compatible servers. */
// shortcut: presets are code, not settings; move to a ui.ai.* list setting if admins ask to edit them.
export const BASE_URL_PRESETS: Record<string, { label: string; url: string }[]> = {
  openai: [
    { label: "OpenAI", url: "https://api.openai.com/v1" },
    { label: "Ollama", url: "http://localhost:11434/v1" },
    { label: "LM Studio", url: "http://localhost:1234/v1" },
    { label: "vLLM", url: "http://localhost:8000/v1" },
    { label: "Azure-style", url: "https://YOUR-RESOURCE.openai.azure.com/openai/v1" },
  ],
  openrouter: [{ label: "OpenRouter", url: "https://openrouter.ai/api/v1" }],
  anthropic: [{ label: "Anthropic", url: "https://api.anthropic.com" }],
  gemini: [{ label: "Gemini", url: "https://generativelanguage.googleapis.com/v1beta" }],
};

/** Where to get an API key, per provider type. */
export const KEY_PAGES: Record<string, string> = {
  openai: "https://platform.openai.com/api-keys",
  openrouter: "https://openrouter.ai/keys",
  anthropic: "https://console.anthropic.com/settings/keys",
  gemini: "https://aistudio.google.com/apikey",
};

/** What deleting a provider deletes; `ownKeyCount` is undefined when the server doesn't say (not an admin, older server). */
export function deletedWhat(ownKeyCount: number | undefined): string {
  if (ownKeyCount === undefined) return "Its configuration and stored key are deleted. Personal keys people stored for it are deleted too.";
  if (ownKeyCount <= 0) return "Its configuration and stored key are deleted.";
  return `Its configuration, its stored key and ${ownKeyCount === 1 ? "1 person's own key" : `${ownKeyCount} people's own keys`} for it are deleted.`;
}

/** "128k context" for a model row. */
export function contextLabel(m: AIModel): string | undefined {
  if (!m.contextTokens) return undefined;
  const k = m.contextTokens / 1000;
  return k >= 1000 ? `${+(k / 1000).toFixed(1)}M context` : `${Math.round(k)}k context`;
}

/** The prices line under the providers: where they come from and how old they are, the details for its tooltip, and the problem (what, why, fix). */
export function pricesLine(s: AIPriceStatus, now = Date.now()): { text: string; detail?: string; problem?: string } {
  const host = hostOf(s.source) || "no source (ai.prices.url is empty)";
  if (!s.fetchedAt)
    return {
      text: s.fetching ? `Fetching model prices from ${host}…` : `No model prices yet · ${host}`,
      problem: s.fetching ? undefined : s.error,
    };
  return {
    text: `Prices from ${host} · ${s.fetching ? "refreshing…" : `updated ${ago(s.fetchedAt, now)}`}`,
    detail: `${s.models.toLocaleString()} priced models from ${s.providers} providers, fetched ${new Date(s.fetchedAt).toLocaleString()} from ${s.source}`,
    problem: s.error && !s.fetching ? `Couldn't refresh the prices: ${s.error} The prices from ${ago(s.fetchedAt, now)} stay in use.` : undefined,
  };
}
