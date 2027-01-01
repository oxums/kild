// A page that is being left still hears its last click, effect or timer. What it writes into its address then must not
// reach the next page, and what a page writes into its own address must never be lost.
import { createMemoryHistory } from "@tanstack/react-router";
import { beforeEach, expect, it, vi } from "vitest";

vi.mock("@/shell/CanvasPage", () => ({ CanvasPage: () => null }));
vi.mock("@/shell/AppShell", () => ({ AppShell: () => null }));
vi.mock("@/shell/RootLayout", () => ({ RootLayout: () => null }));

const { auditRoute, canvasRoute, dashboardRoute, router, settingsRoute, tracesRoute } = await import("./router");

const history = createMemoryHistory();
router.update({ ...router.options, history });
history.subscribe(() => {}); // or the router loads the page, and asks a server who is signed in

const at = () => history.location.href;
/** The address is the next page's already, while the page before is still drawn. */
const go = (path: string) => {
  history.push(path);
  router.updateLatestLocation();
};
const write = (from: string) => void router.navigate({ from, search: (s: object) => ({ ...s, late: "1" }), replace: true } as never);

beforeEach(() => go("/"));

it.each([
  ["a dashboard, back to the list", dashboardRoute.fullPath, "/p/prj_1/dashboards/d_1", "/p/prj_1/dashboards"],
  ["the canvas, to its environment's metrics", canvasRoute.fullPath, "/p/prj_1/e/env_1", "/p/prj_1/e/env_1/metrics"],
  ["the list of traces, to one of them", tracesRoute.fullPath, "/p/prj_1/traces", "/p/prj_1/traces/t_1"],
  ["the settings, to one of their pages", settingsRoute.fullPath, "/settings", "/settings/nodes"],
])("a late write does not pull anybody back: %s", (_, from, page, next) => {
  go(page);
  go(next);
  write(from);
  expect(at()).toBe(next);
});

it.each([
  ["as the app links to it", canvasRoute.fullPath, "/p/prj_1/e/env_1"],
  ["with a slash at its end", canvasRoute.fullPath, "/p/prj_1/e/env_1/"],
  ["typed with a capital, which opens the page too", auditRoute.fullPath, "/Audit"],
])("a page writes into its own address: %s", (_, from, page) => {
  go(page);
  write(from);
  expect(at()).toContain("late=");
});
