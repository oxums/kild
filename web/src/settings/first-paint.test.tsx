// Every category is there, in its final order, before the server has said anything (GET /v1/config, about a
// megabyte): the answer fills in the values and moves no row.
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { createMemoryHistory, createRootRoute, createRouter, RouterProvider } from "@tanstack/react-router";
import { act } from "react";
import { createRoot } from "react-dom/client";
import { expect, it, vi } from "vitest";
import { setApi, type KildApi } from "@/api/api";
import { sessionQuery } from "@/api/queries";
import { settingDefs } from "./defs.gen";
import { serverDefs } from "./server-defs.gen";
import { SettingsScreen } from "./SettingsScreen";
import { showServerDefs } from "./store";
import type { ResolvedSetting, SettingDef } from "./types";

vi.mock("@/live/LiveProvider", async (real) => ({ ...(await real<object>()), useTopic: () => {}, useLiveStatus: () => "open" }));
(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
Element.prototype.scrollIntoView = () => {};
Element.prototype.getAnimations ??= () => [];
globalThis.ResizeObserver ??= class {
  observe() {}
  unobserve() {}
  disconnect() {}
};

it("shows every category before the server's answer, and the answer moves nothing", async () => {
  const never = () => new Promise<never>(() => {});
  let answer!: (a: { defs: SettingDef[]; values: ResolvedSetting[] }) => void;
  vi.stubGlobal("fetch", never);
  setApi(new Proxy({}, { get: (_, k) => (k === "settings" ? () => new Promise((r) => (answer = r)) : never) }) as KildApi);
  const qc = new QueryClient();
  qc.setQueryData(sessionQuery.queryKey, { user: { id: "usr_1", role: "owner" }, setupComplete: true } as never);
  const nothing = () => {};
  const route = createRootRoute({ component: () => <SettingsScreen query="" onQueryChange={nothing} onScopeChange={nothing} /> });
  const router = createRouter({ routeTree: route, history: createMemoryHistory() });
  const el = document.body.appendChild(document.createElement("div"));
  const root = createRoot(el);
  await showServerDefs(true); // the route's loader
  await act(async () => root.render(<QueryClientProvider client={qc}><RouterProvider router={router as never} /></QueryClientProvider>));

  const seen = (attr: string) => [...el.querySelectorAll(`[data-${attr}]`)].map((e) => e.getAttribute(`data-${attr}`));
  const groups = seen("group");
  const rows = seen("setting");
  // One of each kind: a card of its own, server settings only, a card with covered settings, the last one.
  expect(groups).toEqual(expect.arrayContaining(["update", "AI", "Networking", "Builders", "Coding", "statuspage.page", "Nodes", "Sandboxes", "GeoIP", "kild connect"]));
  expect(el.querySelectorAll('nav[aria-label="Setting groups"] li')).toHaveLength(groups.length);
  // Every template setting is in the one Templates section, beside the other sources of what is deployed.
  expect(groups.filter((g) => g!.includes("templates"))).toEqual(["ui.templates"]);
  expect(groups.indexOf("ui.templates")).toBe(groups.indexOf("registry.login") + 1);
  // Its value isn't known: a placeholder, no control that shows the default as if it were set.
  const row = () => el.querySelector('[data-setting="coding.max_concurrent"]')!;
  expect(row().querySelector("[aria-busy]")).not.toBeNull();
  expect(row().querySelector("input")).toBeNull();

  const values = [...settingDefs, ...serverDefs].map((d): ResolvedSetting => ({ key: d.key, value: d.key === "coding.max_concurrent" ? 7 : d.default, source: "default" }));
  answer({ defs: [...settingDefs, ...serverDefs], values });
  for (let i = 0; i < 5; i++) await act(async () => new Promise((r) => setTimeout(r, 5))); // the controls are made in the background
  expect(seen("group")).toEqual(groups);
  expect(seen("setting")).toEqual(rows);
  expect(row().querySelector("[aria-busy]")).toBeNull();
  expect(row().querySelector<HTMLInputElement>("input[id]")!.value).toBe("7");
  act(() => root.unmount());
});
