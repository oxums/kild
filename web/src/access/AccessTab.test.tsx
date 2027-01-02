// The Access section of a database (D327) in its panel: under Settings, with
// the ways in but none of the web-only parts a service has.
import { QueryClientProvider } from "@tanstack/react-query";
import { MotionGlobalConfig } from "motion/react";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { setApi, type KildApi } from "@/api/api";
import { qk } from "@/api/queries";
import { queryClient } from "@/app/queryClient";
import { ServicePanel } from "@/panel/ServicePanel";
import { accessMenu } from "./actions";
import { accessApi } from "./api";

vi.mock("@tanstack/react-router", async (real) => ({ ...(await real<object>()), useNavigate: () => vi.fn(), useRouter: () => ({ latestLocation: { search: {} }, state: { location: { pathname: "" } }, navigate: vi.fn() }), useSearch: () => ({}) }));
vi.mock("@/panel/ops", async (real) => ({ ...(await real<object>()), stage: vi.fn(async () => null) }));
const { stage } = await import("@/panel/ops");

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
MotionGlobalConfig.skipAnimations = true;

let el: HTMLDivElement;
let root: Root;
const policy = { protected: true, methods: { tokens: true }, paths: ["/admin"], bypass: ["/hook"] };
beforeEach(() => {
  el = document.createElement("div");
  document.body.append(el);
  root = createRoot(el);
  vi.stubGlobal("fetch", async () => new Response("[]"));
  vi.stubGlobal("ResizeObserver", class { observe() {} unobserve() {} disconnect() {} });
  vi.spyOn(accessApi, "shares").mockResolvedValue([]);
  vi.spyOn(accessApi, "view").mockResolvedValue({
    canEdit: true, canDeploy: true, own: false, fromDefault: true, default: { policy }, defaultFrom: { kind: "project", id: "p", name: "Shop" }, signIn: "https://x.example.com/.kild/access/login", suggest: ["/healthz"],
    policy,
    ready: { email: true, publicUrl: true, reservedPath: "/.kild", routers: false, sso: [], tailscale: true }, status: { hasPassword: false, tokens: [] },
  } as never);
});
afterEach(() => {
  act(() => root.unmount());
  el.remove();
  queryClient.clear();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

const open = async (kind: "database" | "service") => {
  const resource = { id: "res_1", environmentId: "env_1", name: "db", kind, icon: { kind: "emoji", value: "x" }, config: {}, volumes: [], variables: [], hostname: "db", hostnameAuto: true, internalHost: "db.internal" };
  const view = { environment: { id: "env_1", projectId: "p" }, resources: [resource], changeset: null, seq: 0 };
  setApi({ environmentView: async () => view, projects: async () => ({ projects: [] }), deployments: async () => [], variables: async () => [], settings: async () => ({ defs: [], values: [] }) } as unknown as KildApi);
  queryClient.setQueryData(qk.env("env_1"), view as never);
  await act(async () => root.render(<QueryClientProvider client={queryClient}><ServicePanel envId="env_1" resourceId="res_1" tab="access" onTabChange={vi.fn()} onClose={vi.fn()} /></QueryClientProvider>));
  for (let i = 0; i < 6; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
};
const WEB_ONLY = ["Where it asks", "Never ask on", "Only these domains", "Share", "/access/login", "can't run access checks"];

it("a database's Access sits in Settings, without the web-only parts", async () => {
  await open("database");
  const sections = el.querySelector('[aria-label="Sections"]')!.textContent;
  expect(sections).toContain("General");
  expect(sections).toContain("Access");
  expect(el.textContent).toContain("Ways in");
  expect(el.textContent).toContain("not the public port itself, which stays reachable directly");
  expect(el.textContent).toContain("KILD_TCP_TOKEN");
  for (const t of WEB_ONLY) expect(el.textContent).not.toContain(t);
});

it("a service keeps them, under Router", async () => {
  await open("service");
  expect(el.querySelector('[aria-label="Sections"]')!.textContent).toContain("Rules");
  expect(el.textContent).not.toContain("not the public port itself");
  for (const t of WEB_ONLY) expect(el.textContent).toContain(t);
});

it("a database's own copy of a web default drops its paths", async () => {
  await open("database");
  await act(async () => el.querySelector<HTMLElement>('[role=switch][aria-label="Password"]')!.click());
  const save = [...el.querySelectorAll("button")].find((b) => b.textContent!.includes("Apply") && b.textContent!.includes("Stage"))!;
  await act(async () => save.click());
  expect(stage).toHaveBeenCalledWith("env_1", "res_1", { config: { access: { protected: true, methods: expect.objectContaining({ password: true }) } } }, "access policy");
});

it("the canvas menu offers Access on a database, and Share only on a service", async () => {
  const labels = () => accessMenu("env_1", "res_1").map((m) => ("label" in m ? m.label : ""));
  await open("database");
  expect(labels()).toEqual(["Access…"]);
  await open("service");
  expect(labels()).toEqual(["Share…", "Access…"]);
});
