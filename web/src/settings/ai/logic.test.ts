import { describe, expect, it } from "vitest";
import type { ComponentCatalogItem } from "@/api/types";
import type { AIProvider } from "./api";
import { contextLabel, defaultProvider, deletedWhat, effortOptions, fieldsOf, hostOf, matchModel, modelEffortLevels, nextName, orderCatalog, pickProvider, pricesLine, providerOptions, selectedModel, sortProviders } from "./logic";

const prov = (id: string, o: Partial<AIProvider> = {}): AIProvider => ({
  id,
  name: id,
  component: "ai/openai",
  type: "openai",
  displayName: "OpenAI",
  enabled: true,
  isDefault: false,
  state: "serving",
  available: true,
  models: [],
  modelsLive: true,
  effortLevels: [],
  promptCaching: false,
  ownKey: false,
  ...o,
});

describe("AI provider logic", () => {
  it("takes the next free name", () => {
    expect(nextName("OpenAI", [])).toBe("OpenAI");
    expect(nextName("OpenAI", ["OpenAI"])).toBe("OpenAI 2");
    expect(nextName("OpenAI", ["openai", "OpenAI 2"])).toBe("OpenAI 3");
    expect(nextName("Gemini", ["OpenAI"])).toBe("Gemini");
  });

  it("resolves the default: the default instance when on, else the only one on", () => {
    expect(defaultProvider([prov("a"), prov("b", { isDefault: true })])?.id).toBe("b");
    expect(defaultProvider([prov("a"), prov("b", { isDefault: true, enabled: false })])?.id).toBe("a");
    expect(defaultProvider([prov("a"), prov("b")])).toBeUndefined();
    expect(pickProvider([prov("a"), prov("b")], "b")?.id).toBe("b");
    expect(pickProvider([prov("a")], "gone")).toBeUndefined();
  });

  it("sorts default first, then on, then by name", () => {
    expect(sortProviders([prov("c", { enabled: false }), prov("b"), prov("a", { isDefault: true })]).map((p) => p.id)).toEqual(["a", "b", "c"]);
  });

  it("builds picker options with the inherited choice first and reasons on the rest", () => {
    const items = [prov("on", { isDefault: true, models: [{ id: "m", name: "M", contextTokens: 0, maxOutputTokens: 0, default: true }] }), prov("off", { enabled: false })];
    const o = providerOptions(items, "", { label: "Default", provider: items[0] });
    expect(o.map((x) => x.value)).toEqual(["", "on", "off"]);
    expect(o[0]!.label).toBe("Default (on)");
    expect(o[1]!.description).toBe("OpenAI · 1 models");
    expect(o[2]).toMatchObject({ disabled: true, badge: "off", description: "OpenAI · Turned off" });
    // The stored pick stays selectable even when off, and a deleted one shows as missing.
    expect(providerOptions(items, "off", { label: "Default" }).find((x) => x.value === "off")?.disabled).toBe(false);
    expect(providerOptions(items, "gone", { label: "Default" }).at(-1)).toMatchObject({ value: "gone", badge: "missing" });
  });

  it("offers effort levels after the inherited one, keeping an unknown stored value", () => {
    const levels = ["low", "high"];
    expect(effortOptions(levels, "", "Default").map((x) => x.value)).toEqual(["", "low", "high"]);
    expect(effortOptions(levels, "max", "Same").map((x) => x.label)).toEqual(["Same", "Low", "High", "Max"]);
    expect(effortOptions([], "", "Default")).toHaveLength(1);
  });

  it("takes effort levels from the selected model, falling back to the provider's", () => {
    const mod = (id: string, effortLevels?: string[]) => ({ id, name: id, contextTokens: 0, maxOutputTokens: 0, default: false, effortLevels });
    const p = prov("a", { defaultModel: "big", effortLevels: ["low", "high"], models: [mod("big", ["low", "high"]), mod("tiny", []), mod("mid", ["low", "medium", "high"]), mod("old")] });
    expect(modelEffortLevels(p, "mid")).toEqual(["low", "medium", "high"]);
    // No pick: the provider's default model.
    expect(selectedModel(p, "")?.id).toBe("big");
    expect(modelEffortLevels(p, "")).toEqual(["low", "high"]);
    // A model without effort has none, not the provider's.
    expect(modelEffortLevels(p, "tiny")).toEqual([]);
    // Typed by name (not listed), or a model without per-model levels: the provider's.
    expect(selectedModel(p, "typed")).toBeUndefined();
    expect(modelEffortLevels(p, "typed")).toEqual(["low", "high"]);
    expect(modelEffortLevels(p, "old")).toEqual(["low", "high"]);
    expect(modelEffortLevels(undefined, "mid")).toEqual([]);
  });

  it("says whose own keys a delete takes with it", () => {
    expect(deletedWhat(3)).toContain("3 people's own keys");
    expect(deletedWhat(1)).toContain("1 person's own key for it");
    expect(deletedWhat(0)).toBe("Its configuration and stored key are deleted.");
    expect(deletedWhat(undefined)).toContain("Personal keys people stored for it are deleted too.");
  });

  it("orders the Add provider tiles and hides test-only types", () => {
    const c = (component: string, displayName = component): ComponentCatalogItem => ({ component, displayName, schema: {}, defaults: {} });
    const got = orderCatalog([c("ai/gemini"), c("ai/fake"), c("c/container"), c("ai/zeta", "Zeta"), c("ai/openai"), c("ai/anthropic"), c("ai/openrouter")]);
    expect(got.map((x) => x.component)).toEqual(["ai/openai", "ai/openrouter", "ai/anthropic", "ai/gemini", "ai/zeta"]);
  });

  it("finds the base URL, key and model fields", () => {
    expect(fieldsOf({ properties: { baseUrl: {}, apiKey: { "x-secret": true }, defaultModel: {}, maxTokens: {} } })).toEqual({ baseUrl: "baseUrl", key: "apiKey", model: "defaultModel" });
    expect(fieldsOf({ properties: { other: {} } })).toEqual({ baseUrl: undefined, key: undefined, model: undefined });
  });

  it("matches models by id and name and labels context sizes", () => {
    const m = { id: "gpt-5-mini", name: "GPT-5 mini", contextTokens: 400_000, maxOutputTokens: 0, default: false };
    expect(matchModel(m, "5 mini")).toBe(true);
    expect(matchModel(m, "claude")).toBe(false);
    expect(contextLabel(m)).toBe("400k context");
    expect(contextLabel({ ...m, contextTokens: 1_048_576 })).toBe("1M context");
    expect(contextLabel({ ...m, contextTokens: 0 })).toBeUndefined();
  });

  it("shows a base URL's host", () => {
    expect(hostOf("https://api.openai.com/v1")).toBe("api.openai.com");
    expect(hostOf("http://localhost:11434/v1")).toBe("localhost:11434");
    expect(hostOf(undefined)).toBeUndefined();
  });
});

describe("prices line", () => {
  const now = Date.parse("2026-12-17T12:00:00Z");
  const base = { source: "https://models.dev/api.json", providers: 0, models: 0, fetching: false };
  it("says where the prices come from and how old they are", () => {
    const l = pricesLine({ ...base, fetchedAt: "2026-12-17T09:00:00Z", providers: 5, models: 1200 }, now);
    expect(l.text).toBe("Prices from models.dev · updated 3h ago");
    expect(l.detail).toContain("priced models from 5 providers");
    expect(l.problem).toBeUndefined();
  });
  it("keeps old prices on a failed refresh and says so", () => {
    const l = pricesLine({ ...base, fetchedAt: "2026-12-16T12:00:00Z", error: "could not reach models.dev: check the server's internet access." }, now);
    expect(l.problem).toBe("Couldn't refresh the prices: could not reach models.dev: check the server's internet access. The prices from 1d ago stay in use.");
  });
  it("before the first fetch: fetching, or the reason there are none", () => {
    expect(pricesLine({ ...base, fetching: true }, now)).toEqual({ text: "Fetching model prices from models.dev…", problem: undefined });
    expect(pricesLine({ ...base, error: "no internet" }, now)).toEqual({ text: "No model prices yet · models.dev", problem: "no internet" });
    expect(pricesLine({ ...base, source: "" }, now).text).toBe("No model prices yet · no source (ai.prices.url is empty)");
  });
});
