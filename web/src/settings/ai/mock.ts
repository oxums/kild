// Settings → AI in the browser (?mock=1): three provider instances (OpenAI,
// the default; Anthropic; Gemini, turned off) living in the mock server's
// components, so Add, Edit, Duplicate, Delete and the enable switch go through
// the same mock components API the Components page uses. Keys typed into the
// demo are never kept; a key containing "bad" fails the check, to try that path.
import { ApiError } from "@/api/api";
import type { ComponentCatalogItem, ComponentInstance, JsonSchema } from "@/api/types";
import { mockServer } from "@/mock";
import type { MockServer } from "@/mock/server";
import { getSetting } from "@/settings/store";
import type { SettingDef } from "@/settings/types";
import type { AiApi, AIModel, AIPriceStatus, AIProvider, AISelection, AITestResult } from "./api";
import { BASE_URL_PRESETS, pickProvider, typeOf } from "./logic";

const m = (id: string, name: string, ctx: number, out: number, effortLevels: string[], note?: string, def = false): AIModel => ({ id, name, contextTokens: ctx, maxOutputTokens: out, default: def, effortLevels, note });
const GPT = ["minimal", "low", "medium", "high"];
const LMH = ["low", "medium", "high"];

/** What a model server on Kild itself lists (kild:// URLs, from-service.ts). */
const OWN: AIModel[] = [m("qwen3:4b", "qwen3:4b", 40_960, 4_096, []), m("gpt-oss:20b", "gpt-oss:20b", 131_072, 4_096, [])];

const TYPES: Record<string, { displayName: string; icon: string; models: AIModel[]; effort: string[]; caching: boolean; description: string }> = {
  openai: {
    displayName: "OpenAI",
    icon: "svgl:openai",
    description: "GPT models from OpenAI, or any OpenAI-compatible server (Ollama, LM Studio, vLLM, Azure) with a custom base URL.",
    models: [
      m("gpt-5", "GPT-5", 400_000, 128_000, GPT, "$1.25/M in · $10/M out", true),
      m("gpt-5-mini", "GPT-5 mini", 400_000, 128_000, GPT, "$0.25/M in · $2/M out"),
      m("gpt-4.1", "GPT-4.1", 1_047_576, 32_768, [], "$2/M in · $8/M out"),
      m("o4-mini", "o4-mini", 200_000, 100_000, LMH, "deprecated"),
    ],
    effort: GPT,
    caching: true,
  },
  openrouter: {
    displayName: "OpenRouter",
    icon: "svgl:openrouter",
    description: "Hundreds of models from every lab behind one key and one bill.",
    models: [
      m("anthropic/claude-sonnet-5-5", "Claude Sonnet 5.5", 1_000_000, 64_000, LMH, "$3/M in · $15/M out", true),
      m("openai/gpt-5", "GPT-5", 400_000, 128_000, GPT),
      m("google/gemini-2.5-pro", "Gemini 2.5 Pro", 1_048_576, 65_536, ["low", "high"]),
      m("meta-llama/llama-4-maverick", "Llama 4 Maverick", 1_048_576, 16_384, [], "free"),
    ],
    effort: LMH,
    caching: true,
  },
  anthropic: {
    displayName: "Anthropic",
    icon: "svgl:anthropic_white",
    description: "Claude models, with prompt caching and extended thinking.",
    models: [
      m("claude-opus-5-5", "Claude Opus 5.5", 1_000_000, 128_000, ["low", "medium", "high", "max"], "$5/M in · $25/M out"),
      m("claude-sonnet-5-5", "Claude Sonnet 5.5", 1_000_000, 64_000, LMH, "$3/M in · $15/M out", true),
      m("claude-haiku-5-5", "Claude Haiku 5.5", 200_000, 64_000, [], "$1/M in · $5/M out"),
    ],
    effort: LMH,
    caching: true,
  },
  gemini: {
    displayName: "Gemini",
    icon: "svgl:gemini",
    description: "Google's Gemini models through the Gemini API (AI Studio key).",
    models: [m("gemini-2.5-pro", "Gemini 2.5 Pro", 1_048_576, 65_536, ["low", "high"], undefined, true), m("gemini-2.5-flash", "Gemini 2.5 Flash", 1_048_576, 65_536, LMH, "preview")],
    effort: ["low", "high"],
    caching: false,
  },
};

function schemaOf(type: string): JsonSchema {
  const t = TYPES[type]!;
  return {
    type: "object",
    properties: {
      baseUrl: { type: "string", title: "Base URL", format: "uri", default: BASE_URL_PRESETS[type]?.[0]?.url, description: "The API's address. Change it for a proxy, a gateway or a compatible server." },
      apiKey: { type: "string", title: "API key", "x-secret": true, "x-action": "test", description: "Used for everyone who hasn't set their own key." },
      defaultModel: { type: "string", title: "Default model", examples: t.models.map((x) => x.id), description: "Asked when nobody picked a model in Settings → AI." },
      requestTimeoutSeconds: { type: "integer", title: "Request timeout", minimum: 5, maximum: 600, default: 120, "x-ui": { unit: "s", advanced: true } },
    },
  };
}

export const aiCatalogItems: ComponentCatalogItem[] = Object.entries(TYPES).map(([type, t]) => ({
  component: `ai/${type}`,
  displayName: t.displayName,
  description: t.description,
  icon: t.icon,
  schema: schemaOf(type),
  defaults: { baseUrl: BASE_URL_PRESETS[type]?.[0]?.url, requestTimeoutSeconds: 120 },
}));

/** A template instance for mock createComponent when no instance of the type exists yet. */
export function aiTemplate(component: string): ComponentInstance | undefined {
  const type = typeOf(component);
  if (!component.startsWith("ai/") || !TYPES[type]) return undefined;
  return { id: "", kind: "ai", component, version: "0.1.0", name: TYPES[type].displayName, isDefault: false, enabled: true, state: "created", restarts: 0, config: {}, configSchema: schemaOf(type), updatedAt: new Date().toISOString() };
}

/** Adds the demo's AI providers to a mock state that has none (older sessions included). */
export function seedAiComponents(server: MockServer) {
  const s = server.state;
  if (s.components.some((c) => c.kind === "ai")) return;
  const now = new Date().toISOString();
  const add = (id: string, type: string, name: string, extra: Partial<ComponentInstance>, key?: string) => {
    s.components.push({
      id,
      kind: "ai",
      component: `ai/${type}`,
      version: "0.1.0",
      name,
      isDefault: false,
      enabled: true,
      state: "serving",
      restarts: 0,
      config: { baseUrl: BASE_URL_PRESETS[type]?.[0]?.url, defaultModel: TYPES[type]!.models.find((x) => x.default)?.id, requestTimeoutSeconds: 120 },
      configSchema: schemaOf(type),
      updatedAt: now,
      ...extra,
    });
    s.transitions[id] = [];
    if (key) s.secrets[id] = { apiKey: key };
  };
  add("cmp_ai_openai", "openai", "OpenAI", { isDefault: true }, "sk-demo");
  add("cmp_ai_anthropic", "anthropic", "Anthropic", {}, "sk-ant-demo");
  add("cmp_ai_gemini", "gemini", "Gemini", { enabled: false, state: "stopped" });
  server.persist();
}

/** The server's ai.* setting defs, so ?mock=1 lists them under Settings → AI. */
export const aiMockDefs: SettingDef[] = [
  { key: "ai.instance", kind: "string", default: "", title: "Provider", description: "The AI provider the assistant asks. Empty: the default provider.", group: "AI", scopes: ["workspace", "project"], client: false, widget: "ai-provider" },
  { key: "ai.model", kind: "string", default: "", title: "Model", description: "The model the assistant asks. Empty: the provider's default model.", group: "AI", scopes: ["workspace", "project"], client: false, widget: "ai-model" },
  { key: "ai.effort", kind: "string", default: "", title: "Effort", description: "How hard the model thinks before it answers. Empty: the provider's own setting.", group: "AI", scopes: ["workspace", "project"], client: false, widget: "ai-effort" },
  { key: "ai.coding.instance", kind: "string", default: "", title: "Coding provider", description: "The provider coding tasks ask. Empty: the same as the assistant (ai.instance).", group: "AI", scopes: ["workspace", "project"], client: false, widget: "ai-provider" },
  { key: "ai.coding.model", kind: "string", default: "", title: "Coding model", description: "Empty: the same as the assistant (ai.model).", group: "AI", scopes: ["workspace", "project"], client: false, widget: "ai-model" },
  { key: "ai.coding.effort", kind: "string", default: "", title: "Coding effort", description: "Empty: the same as the assistant (ai.effort).", group: "AI", scopes: ["workspace", "project"], client: false, widget: "ai-effort" },
  { key: "assistant.query.instance", kind: "string", default: "", title: "Query writer: provider", description: "The provider the query bar's spark button asks. Empty: the same as the assistant (ai.instance).", group: "AI", scopes: ["workspace", "project"], client: false, widget: "ai-provider" },
  { key: "assistant.query.model", kind: "string", default: "", title: "Query writer: model", description: "The model the query bar's spark button asks. A small, fast model answers sooner. Empty: the assistant's model (ai.model).", group: "AI", scopes: ["workspace", "project"], client: false, widget: "ai-model" },
  { key: "assistant.query.effort", kind: "string", default: "low", title: "Query writer: effort", description: "How hard the model thinks before it writes a query. Low answers soonest. Empty: the assistant's effort (ai.effort).", group: "AI", scopes: ["workspace", "project"], client: false, widget: "ai-effort" },
  { key: "assistant.query.fast", kind: "bool", default: true, title: "Query writer: fast tier", description: "Ask for the provider's fast tier: sooner, at about twice the price per token.", group: "AI", scopes: ["workspace", "project"], client: false },
  { key: "ai.turn.max_tokens", kind: "int", default: 0, title: "Longest reply", description: "The most tokens one model reply may use.", group: "AI", scopes: ["workspace", "project"], client: false, min: 0, max: 1_000_000, unit: "tokens", zero: "Provider default" },
  { key: "ai.loop.max_turns", kind: "int", default: 25, title: "Model turns per request", description: "How many times the assistant may call the model (and its tools) to answer one message.", group: "AI", scopes: ["workspace", "project"], client: false, min: 1, max: 1000 },
  { key: "ai.spend.monthly_tokens", kind: "int", default: 0, title: "Monthly token limit", description: "Tokens a workspace may use per calendar month (UTC); the assistant stops when it is reached.", group: "AI", scopes: ["workspace"], client: false, min: 0, max: 10_000_000_000, unit: "tokens", zero: "No limit" },
  { key: "ai.tool_result.max_bytes", kind: "int", default: 49152, title: "Tool result size", description: "Longest tool output sent back to the model; the rest is cut.", group: "AI", scopes: null, client: false, min: 1024, max: 4 * 1024 * 1024, unit: "B", advanced: true },
  { key: "ai.prices.url", kind: "string", default: "https://models.dev/api.json", title: "Model prices source", description: "Where the price notes in the model pickers come from: models.dev's catalog or a mirror of it. Empty: never fetched. In the demo, a URL without \"models.dev\" fails, to try that path.", group: "AI", scopes: null, client: false, advanced: true },
  { key: "ai.prices.refresh", kind: "enum", default: "off", options: ["off", "daily", "weekly"], title: "Model prices refresh", description: "Fetch the price catalog again on its own. off: only when Kild first starts and on Refresh prices.", group: "AI", scopes: null, client: false, advanced: true },
  { key: "ai.user_key", kind: "string", default: "", title: "Your own API key (old)", description: "Deprecated: set your own key per provider in Settings → AI → Providers instead.", group: "AI", scopes: ["user"], client: false, secret: true, advanced: true },
];

const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
async function wait(extra = 0) {
  const lo = getSetting("ui.mock.latency_min");
  const hi = getSetting("ui.mock.latency_max");
  await sleep(lo + Math.random() * Math.max(0, hi - lo) + extra);
}

/** Your own keys, per provider (kept only for this page load). */
const ownKeys = new Map<string, string>();
/** The demo's price catalog: fetched three hours before the page loaded. */
let prices: AIPriceStatus = { source: "https://models.dev/api.json", fetchedAt: new Date(Date.now() - 3 * 3_600_000).toISOString(), providers: 118, models: 2_412, fetching: false };

/** Other people's own keys, so Delete can say whose keys go with it. */
const othersKeys: Record<string, number> = { cmp_ai_openai: 2 };

export function mockAiApi(): AiApi {
  const server = () => {
    const s = mockServer();
    if (!s) throw new ApiError(503, "The demo backend isn't running", "Reload the page with ?mock=1.");
    seedAiComponents(s);
    return s;
  };
  const instances = () => server().state.components.filter((c) => c.kind === "ai");

  function view(c: ComponentInstance): AIProvider {
    const type = typeOf(c.component);
    const t = TYPES[type];
    const own = !!(c.config.baseUrl as string | undefined)?.startsWith("kild://");
    const key = ownKeys.get(c.id) ?? server().state.secrets[c.id]?.apiKey ?? (own ? "none needed" : undefined);
    // Booting counts as running: the demo boots in about two seconds.
    const running = c.enabled && !["failed", "backoff", "stopped", "draining"].includes(c.state);
    const problem = !c.enabled
      ? `${c.name} is turned off: turn it on in Settings → AI → Providers.`
      : !key
        ? `${c.name} has no API key: add one in Edit… (apiKey), or set your own key from its menu.`
        : /bad/i.test(key)
          ? `${t?.displayName ?? c.name} refused the key (401 Unauthorized): it is wrong or revoked. Create a new one at the provider and save it in Edit… or as your own key.`
          : !running
            ? `${c.name} is ${c.state}: wait for it to start, or open it in Components to see why.`
            : undefined;
    const models = own ? OWN : (t?.models ?? []);
    const defaultModel = (c.config.defaultModel as string | undefined) || models.find((x) => x.default)?.id || models[0]?.id;
    // The provider's levels are its default model's; the type's list stands in for a model it doesn't know.
    const effort = models.find((x) => x.id === defaultModel)?.effortLevels ?? t?.effort ?? [];
    return {
      id: c.id,
      name: c.name,
      component: c.component,
      type,
      displayName: t?.displayName ?? type,
      icon: t?.icon,
      customIcon: c.icon,
      enabled: c.enabled,
      isDefault: c.isDefault,
      state: c.state,
      stateMessage: c.stateMessage,
      baseUrl: c.config.baseUrl as string | undefined,
      available: !problem,
      problem,
      testWakes: own || undefined,
      defaultModel,
      models: models.map((x) => ({ ...x, default: x.id === defaultModel })),
      // Live once it answered; the built-in list while it is off.
      modelsLive: c.enabled && !!key,
      effortLevels: effort,
      defaultEffort: effort.includes("medium") ? "medium" : effort[0],
      promptCaching: t?.caching ?? false,
      ownKey: ownKeys.has(c.id),
      ownKeyCount: server().state.user.role === "user" ? undefined : (othersKeys[c.id] ?? 0) + Number(ownKeys.has(c.id)),
    };
  }

  const setting = (k: string) => (server().state.settings[k] as string | undefined) || "";
  function selection(items: AIProvider[], inst: string, model: string, effort: string, fallback?: AISelection): AISelection {
    const p = pickProvider(items, inst) ?? (inst ? undefined : fallback?.provider ? items.find((x) => x.id === fallback.provider) : undefined);
    if (!p) return { problem: inst ? `The provider “${inst}” doesn't exist any more: pick another in Settings → AI (ai.instance).` : "No AI provider is on: add one in Settings → AI → Providers, or turn one on." };
    return { provider: p.id, model: model || fallback?.model || p.defaultModel, effort: effort || fallback?.effort || p.defaultEffort, problem: p.problem };
  }

  async function test(id: string): Promise<AITestResult> {
    await wait(200 + Math.random() * 500);
    const c = instances().find((x) => x.id === id);
    if (!c) throw new ApiError(404, "Provider not found", "It may have been deleted. Reload Settings → AI.");
    const p = view(c);
    return { ok: p.available, message: p.available ? `${p.name} answered and lists ${p.models.length} models.` : p.problem!, latencyMs: p.available ? Math.round(120 + Math.random() * 380) : 0, provider: p };
  }

  return {
    async providers() {
      await wait();
      const items = instances().map(view);
      const assistant = selection(items, setting("ai.instance"), setting("ai.model"), setting("ai.effort"));
      const coding = selection(items, setting("ai.coding.instance") || setting("ai.instance"), setting("ai.coding.model"), setting("ai.coding.effort"), assistant);
      return { items, assistant, coding, canManage: server().state.user.role !== "user", prices };
    },
    test,
    async setKey(id, key) {
      if (!key.trim()) throw new ApiError(422, "The key is empty", "Paste the API key you created at the provider.");
      ownKeys.set(id, key.trim());
      return test(id);
    },
    async removeKey(id) {
      await wait();
      ownKeys.delete(id);
    },
    async refreshPrices() {
      if (server().state.user.role === "user") throw new ApiError(403, "Only admins can refresh the prices", "Ask an admin of this instance, or turn on ai.prices.refresh (daily or weekly).");
      await wait(400 + Math.random() * 900);
      const url = (server().state.settings["ai.prices.url"] as string | undefined) ?? "https://models.dev/api.json";
      const at = new Date().toISOString();
      if (!url) prices = { ...prices, source: prices.fetchedAt ? prices.source : "", error: "ai.prices.url is empty, so model prices are off: set it to https://models.dev/api.json (or a mirror) in Settings → AI.", failedAt: at };
      else if (!url.includes("models.dev")) prices = { ...prices, error: `could not reach ${url} (no such host): check the server's internet access and DNS, set HTTPS_PROXY if it needs a proxy, or point ai.prices.url at a mirror.`, failedAt: at };
      else prices = { source: url, fetchedAt: at, providers: 118, models: 2_412 + Math.round(Math.random() * 20), fetching: false };
      return prices;
    },
    async status() {
      await wait();
      const limit = Number(server().state.settings["ai.spend.monthly_tokens"] ?? 0);
      return { monthlyTokenLimit: limit, usage: { inputTokens: 1_284_000, outputTokens: 312_400, cacheReadTokens: 2_100_000, turns: 214, month: new Date().toISOString().slice(0, 7) } };
    },
  };
}
