// The sheet of a deployment lives with the panel it is in and with the address, which the router draws a moment later
// than it changes. It has stood over another service, opened again after it was closed, and stayed after Back.
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { createMemoryHistory, createRootRoute, createRoute, createRouter, RouterProvider, useSearch } from "@tanstack/react-router";
import { StrictMode, useEffect } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { setApi, type KildApi } from "@/api/api";
import { DeploymentSheet } from "./DeploymentSheet";
import { closeDeployment, openDeployment } from "./panel-store";

const none = vi.hoisted(() => () => null);
// Writes its filter when it comes, as the real one does.
vi.mock("@/logs/LogView", () => ({
  LogView: ({ onFilterChange }: { onFilterChange(f: object): void }) => {
    useEffect(() => onFilterChange({ q: "", levels: [] }), [onFilterChange]);
    return null;
  },
}));
vi.mock("@/live/LiveProvider", async (real) => ({ ...(await real<object>()), useTopic: () => {} }));
vi.mock("@/fixes/Suggestions", () => ({ DeploymentFix: none }));
vi.mock("@/release/RolloutBar", () => ({ RolloutBar: none }));
vi.mock("@/forgebuild/CiCard", () => ({ CiCard: none }));
vi.mock("@/nodes/Replicas", () => ({ DeploymentReplicas: none }));
vi.mock("@/scan/SecurityTab", () => ({ SecurityTab: none, securityLabel: () => "Security", useDeploymentScan: () => ({}) }));

const LAG = 30;
/** What the router waits for before it draws an address, as for a page that is fetched. */
const soon = () => new Promise<void>((r) => setTimeout(r, LAG));
let road = soon;
/** In short turns, and without act: it waits for the router, and what is tested happens before that has drawn. */
const turns = async (n: number, until = () => false) => {
  while (n-- && !until()) await new Promise((r) => setTimeout(r, 5));
};
/** Until the router has drawn the address, whatever wrote to it meanwhile. */
const settle = () => turns(LAG);
const shown = () => !!document.querySelector("[data-modal]:not([data-closed], [data-ending-style])");

function Panel() {
  const { sel } = useSearch({ strict: false }) as { sel?: string };
  return sel ? <DeploymentSheet key={sel} /> : null;
}

let root: Root;
let list: Promise<void>;
async function come(at: string) {
  setApi({ deployments: async (id: string) => (await list, [{ id: `${id}-dep`, resourceId: id, environmentId: "e", state: "active", revision: 1, createdAt: "2027-01-01T00:00:00Z", updatedAt: "2027-01-01T00:00:00Z" }]), environmentView: () => new Promise(() => {}) } as unknown as KildApi);
  const top = createRootRoute();
  const canvas = createRoute({ getParentRoute: () => top, path: "/canvas", beforeLoad: () => road(), component: Panel });
  const other = createRoute({ getParentRoute: () => top, path: "/other", component: () => null });
  const router = createRouter({ routeTree: top.addChildren([canvas, other]), history: createMemoryHistory({ initialEntries: [at] }) });
  root = createRoot(document.body.appendChild(document.createElement("div")));
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  root.render(
    <StrictMode>
      <QueryClientProvider client={client}>
        <RouterProvider router={router as never} />
      </QueryClientProvider>
    </StrictMode>,
  );
  await settle();
  return {
    start: (to: string) => void router.navigate({ href: to }),
    dep: () => (router.latestLocation.search as { dep?: string }).dep,
    go: (to: string) => (void router.navigate({ href: to }), settle()),
    back: () => (router.history.back(), settle()),
    forward: () => (router.history.forward(), settle()),
  };
}
beforeEach(() => {
  list = Promise.resolve();
  road = soon;
});
afterEach(() => {
  root.unmount();
  document.body.replaceChildren();
});

it("opens with its address and ends with its panel", async () => {
  const at = await come("/canvas?sel=a&dep=a-dep");
  expect([shown(), at.dep()]).toEqual([true, "a-dep"]);

  await at.go("/canvas?sel=b");
  expect([shown(), at.dep()]).toEqual([false, undefined]);

  openDeployment("b", "b-dep", "security");
  await settle();
  expect([shown(), at.dep()]).toEqual([true, "b-dep:security"]);
  await at.go("/other");
  await at.go("/canvas?sel=b");
  expect([shown(), at.dep()]).toEqual([false, undefined]);
});

it("follows Back and Forward, and stays closed when somebody closed it", async () => {
  const at = await come("/canvas?sel=a");
  await at.go("/canvas?sel=a&dep=a-dep");
  expect(shown()).toBe(true);
  await at.back();
  expect([shown(), at.dep()]).toEqual([false, undefined]);
  await at.forward();
  expect([shown(), at.dep()]).toEqual([true, "a-dep"]);

  closeDeployment();
  await settle();
  expect([shown(), at.dep()]).toEqual([false, undefined]);
});

it("stays closed when it is closed before its address is drawn", async () => {
  const at = await come("/canvas?sel=a");
  openDeployment("a", "a-dep");
  await turns(LAG, () => at.dep() === "a-dep"); // written, and the router is on its way
  expect(at.dep()).toBe("a-dep");
  closeDeployment();
  await settle();
  expect([shown(), at.dep()]).toEqual([false, undefined]);
});

it.each(["/canvas?sel=b", "/canvas?sel=a"])("leaves the address that comes while its deployment still loads alone (%s)", async (next) => {
  let loaded = () => {};
  list = new Promise((r) => (loaded = r));
  const at = await come("/canvas?sel=a&dep=a-dep");
  expect(shown()).toBe(true);
  const draw: (() => void)[] = [];
  road = () => new Promise((r) => void draw.push(r));
  at.start(next);
  loaded(); // the logs come, and write their filter
  await settle();
  road = soon;
  draw.forEach((f) => f());
  await settle();
  expect([shown(), at.dep()]).toEqual([false, undefined]);
});
