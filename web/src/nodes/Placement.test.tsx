// "Where it runs" in the settings form as it is drawn: nothing at all with one
// machine, and with several one number that is never edited in two places.
// Then the replicas of a deployment with "Why here?".
import { QueryClientProvider } from "@tanstack/react-query";
import { MotionGlobalConfig } from "motion/react";
import { act, useEffect, useState, type ReactNode } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { setApi, type KildApi } from "@/api/api";
import { qk } from "@/api/queries";
import type { JsonSchema } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { SchemaForm } from "@/forms/SchemaForm";
import schemas from "@/mock/schemas.gen.json";
import { setPlacementApi, type PlacementApi, type PlacementOptions, type ReplicaPlace } from "./placement-api";
import { DeploymentReplicas, NodeDots } from "./Replicas";

vi.mock("@tanstack/react-router", async (real) => ({ ...(await real<object>()), useNavigate: () => vi.fn(), Link: ({ children }: { children: ReactNode }) => <a href="/">{children}</a> }));
(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
MotionGlobalConfig.skipAnimations = true;

const real = (schemas as unknown as { service: JsonSchema }).service;
const only = (...keys: string[]): JsonSchema => ({ type: "object", properties: Object.fromEntries(keys.map((k) => [k, real.properties![k]!])) });
const FORM = only("replicas", "placement");
const ONE: PlacementOptions = { on: false, nodes: [], regions: [], strategy: "spread" };
const TWO: PlacementOptions = {
  on: true,
  strategy: "spread",
  nodes: [{ id: "server", name: "server", region: "eu", usable: true }, { id: "node_a", name: "ampere", region: "us", usable: true }],
  regions: [{ name: "eu", nodes: 1, usable: 1 }, { name: "us", nodes: 1, usable: 1 }],
};

let el: HTMLDivElement;
let root: Root;
let value: Record<string, unknown>;
const options = vi.fn<PlacementApi["options"]>();
const environment = vi.fn<PlacementApi["environment"]>();

const settle = async () => {
  for (let i = 0; i < 6; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
};
const draw = async (ui: ReactNode) => {
  await act(async () => root.render(<QueryClientProvider client={queryClient}>{ui}</QueryClientProvider>));
  await settle();
};
function Form({ start }: { start: Record<string, unknown> }) {
  const [v, setV] = useState(start);
  useEffect(() => void (value = v), [v]);
  return <SchemaForm schema={FORM} value={v} onChange={setV} />;
}
const text = () => document.body.textContent ?? "";
const button = (name: string) => [...document.querySelectorAll<HTMLElement>("button, [role=radio]")].find((b) => (b.getAttribute("aria-label") ?? b.textContent ?? "").trim() === name);
const press = async (name: string) => {
  const b = button(name);
  if (!b) throw new Error(`no button "${name}" in: ${text()}`);
  await act(async () => b.click());
  await settle();
};

beforeEach(() => {
  vi.stubGlobal("ResizeObserver", class { observe() {} unobserve() {} disconnect() {} });
  el = document.createElement("div");
  document.body.append(el);
  root = createRoot(el);
  options.mockReset().mockResolvedValue(TWO);
  environment.mockReset();
  setApi({ settings: async () => ({ defs: [], values: [] }) } as unknown as KildApi);
  setPlacementApi({ options, environment } as unknown as PlacementApi);
  queryClient.setQueryData(qk.session, { user: { id: "u", role: "owner" }, setupComplete: true } as never);
});
afterEach(() => {
  act(() => root.unmount());
  el.remove();
  queryClient.clear();
  setPlacementApi(null);
});

describe("with one machine", () => {
  it("asks once, and never where anything is", async () => {
    options.mockResolvedValue(ONE);
    await draw(<><Form start={{}} /><DeploymentReplicas envId="env" deploymentId="dep" /><DeploymentReplicas envId="env" deploymentId="dep_2" /></>);
    await draw(<DeploymentReplicas envId="env" deploymentId="dep_3" />);
    expect(options).toHaveBeenCalledTimes(1);
    expect(environment).not.toHaveBeenCalled();
    expect(text()).toBe("");
  });
  it("keeps regions from before in sight, with a way out that keeps their number", async () => {
    options.mockResolvedValue(ONE);
    await draw(<Form start={{ replicas: 1, placement: { regions: { eu: 2, us: 1 } } }} />);
    expect(text()).toContain("It asks for 2 in eu and 1 in us, and there is one machine now.");
    await press("Run it anywhere");
    expect(value).toEqual({ replicas: 3, placement: undefined });
  });
});

describe("where the replicas are", () => {
  const looked = [{ node: "server", name: "server", region: "eu", ok: true, reason: "Picked" }, { node: "node_a", name: "ampere", ok: false, reason: "Not enough memory: 380 MB free, and it needs 512 MB" }];
  const replicas: ReplicaPlace[] = [
    { replica: 0, node: "server", nodeName: "server", region: "eu", state: "placed", reason: "No other replica of the service is on it.", looked },
    { replica: 1, state: "waiting", reason: "No node can take it now. ampere: not enough memory", looked: looked.slice(1) },
    { replica: 2, node: "node_a", nodeName: "ampere", state: "unreachable", reason: "x", looked: [], goneSince: new Date(Date.now() - 60_000).toISOString(), replacedAt: new Date(Date.now() + 240_000).toISOString() },
  ];
  it("a card has one dot per replica, with the machines' names", async () => {
    await draw(<NodeDots replicas={replicas} />);
    const dots = el.querySelector('[role="img"]')!;
    expect(dots.getAttribute("aria-label")).toBe("1 on server; 1 waiting for a node; 1 on ampere, which does not answer");
    expect(dots.children).toHaveLength(3);
    await draw(<NodeDots replicas={replicas.slice(0, 1)} />);
    await vi.waitFor(() => expect(el.querySelector('[role="img"]')).toBeNull()); // it fades out first
  });
});
