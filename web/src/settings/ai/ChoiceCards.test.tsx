// Settings › AI's cards: a click on an effort level shows at once and stays
// (the React Compiler used to cache the card's store read, so the segment
// snapped back until a reload), and a field appears when its def arrives.
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it } from "vitest";
import { setApi, type KildApi } from "@/api/api";
import { loadAnswer, mergeDefs } from "../store";
import type { SettingDef } from "../types";
import { aiKeys, type AIProvider, type AIProviders } from "./api";
import { ChoiceCards } from "./ChoiceCards";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const provider: AIProvider = {
  id: "cmp_ai",
  name: "OpenAI",
  component: "ai/openai",
  type: "openai",
  displayName: "OpenAI",
  enabled: true,
  isDefault: true,
  state: "running",
  available: true,
  models: [],
  modelsLive: false,
  effortLevels: ["low", "medium", "high"],
  promptCaching: false,
  ownKey: false,
};
const data: AIProviders = { items: [provider], assistant: {}, coding: {}, canManage: true };
const effortDef = { key: "ai.effort", kind: "string", default: "", title: "Effort", group: "AI", scopes: ["workspace", "project"], client: false, widget: "ai-effort" } as SettingDef;

let el: HTMLDivElement;
let root: Root;
let saved: unknown[][];

beforeEach(() => {
  el = document.createElement("div");
  document.body.append(el);
  root = createRoot(el);
  saved = [];
  // The server's reply: the value, set at the scope it was written to.
  setApi({
    setSetting: async (key: string, value: unknown, ref: unknown) => {
      saved.push([key, value, ref]);
      return { key, value, source: "override", ref };
    },
  } as unknown as KildApi);
});
afterEach(() => {
  act(() => root.unmount());
  el.remove();
});

const settle = async () => {
  for (let i = 0; i < 5; i++) await act(async () => new Promise((r) => setTimeout(r, 5)));
};
const level = (name: string) => el.querySelector<HTMLElement>(`[role=radiogroup][aria-label="Effort"] [role=radio][aria-label="${name}"]`);

const show = async () => {
  const qc = new QueryClient();
  qc.setQueryData(aiKeys.providers({}), data);
  await act(async () => root.render(<QueryClientProvider client={qc}><ChoiceCards data={data} onAdd={() => {}} onFix={() => {}} /></QueryClientProvider>));
};

describe("Settings › AI choice cards", () => {
  it("shows a field once its def arrives", async () => {
    await show();
    expect(level("High")).toBeNull(); // no def yet: no field
    act(() => mergeDefs([effortDef]));
    expect(level("Default")?.getAttribute("aria-checked")).toBe("true");
  });

  it("the query writer follows the assistant though it thinks less, and Fast turns off", async () => {
    const def = (k: string, kind: string, d: unknown, widget?: string) => ({ ...effortDef, key: `assistant.query.${k}`, kind, default: d, title: `Query writer: ${k}`, widget }) as SettingDef;
    mergeDefs([def("instance", "string", "", "ai-provider"), def("model", "string", "", "ai-model"), def("effort", "string", "low", "ai-effort"), def("fast", "bool", true)]);
    await show();
    const sw = (name: string) => el.querySelector<HTMLElement>(`[role=switch][aria-label="${name}"]`)!;
    const same = sw("The query writer uses the assistant's provider and model");
    expect(same.getAttribute("aria-checked")).toBe("true");
    act(() => sw("Query writer: fast").click());
    await settle();
    expect(saved).toEqual([["assistant.query.fast", false, { scope: "instance" }]]);
    expect(same.getAttribute("aria-checked")).toBe("true");
    act(() => same.click());
    expect(el.querySelector('[aria-label="Query writer: effort"] [role=radio][aria-label="Low"]')?.getAttribute("aria-checked")).toBe("true");
  });

  it("shows a clicked effort level at once and keeps it after the save", async () => {
    loadAnswer({ defs: [effortDef], values: [] }); // before the server's answer the control takes no input
    await show();
    expect(level("Default")?.getAttribute("aria-checked")).toBe("true");
    expect(el.querySelector('[aria-label="Reset Effort"]')).toBeNull();

    act(() => level("High")!.click());
    expect(level("High")?.getAttribute("aria-checked")).toBe("true"); // optimistic, before the server answers
    expect(level("Default")?.getAttribute("aria-checked")).toBe("false");
    await settle();
    expect(saved).toEqual([["ai.effort", "high", { scope: "instance" }]]);
    expect(level("High")?.getAttribute("aria-checked")).toBe("true");
    expect(el.querySelector('[aria-label="Reset Effort"]')).not.toBeNull(); // set here now, so Reset shows

    act(() => level("Low")!.click());
    expect(level("Low")?.getAttribute("aria-checked")).toBe("true");
    await settle();
    expect(level("Low")?.getAttribute("aria-checked")).toBe("true");
  });
});
