// What a notification links to opens, wherever one is when it is clicked.
import { QueryClientProvider } from "@tanstack/react-query";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { setAppContext } from "@/app/context";
import { queryClient } from "@/app/queryClient";
import { LifeHost } from "./LifeHost";
import { setLifeUi, useLifeUi, type LifeUi } from "./store";

vi.mock("@tanstack/react-router", async (real) => ({ ...(await real<object>()), useLocation: () => window.location.search }));
vi.mock("./live", () => ({ useLifeLive: () => {} }));
vi.mock("../travel/queries", async (real) => ({ ...(await real<object>()), useTravelLive: () => {} }));
vi.mock("./HistorySheet", () => ({ HistorySheet: () => null }));
vi.mock("./LifetimeDialog", () => ({ LifetimeDialog: () => null }));
(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

let root: Root;
let el: HTMLElement;
/** What is asked to be open. */
const ui = () => JSON.parse(el.textContent!) as LifeUi;
const Seen = () => JSON.stringify(useLifeUi());
/** The place in the app, and the environment that is open there by then. */
const at = (path: string, envId = "e1") =>
  act(async () => {
    window.history.replaceState(null, "", path);
    setAppContext({ projectId: "p1", envId });
    root.render(
      <QueryClientProvider client={queryClient}>
        <LifeHost />
        <Seen />
      </QueryClientProvider>,
    );
  });

beforeEach(() => {
  setLifeUi({ history: null, lifetime: null });
  el = document.createElement("div");
  root = createRoot(el);
});
afterEach(async () => {
  await act(async () => root.unmount());
  window.history.replaceState(null, "", "/");
});

it("opens a run in the environment one looks at already, once", async () => {
  await at("/p/p1/e/e1");
  expect(ui().history).toBeFalsy();
  await at("/p/p1/e/e1?travel=tvl_1&tab=x");
  expect(ui().history).toMatchObject({ envId: "e1", run: "tvl_1" });
  expect(window.location.search).toBe("?tab=x");
  await act(async () => setLifeUi({ history: null }));
  await at("/p/p1/e/e1?tab=x");
  expect(ui().history).toBeFalsy();
});

it("waits for the environment the link leads to", async () => {
  await at("/p/p1/e/e2?travel=points", "e1");
  expect(ui().history).toBeFalsy();
  await at("/p/p1/e/e2?travel=points", "e2");
  expect(ui().history).toMatchObject({ envId: "e2", list: "points" });
});
