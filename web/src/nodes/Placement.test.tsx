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
  it("draws the same form as without the field, and keeps no space for it", async () => {
    options.mockResolvedValue(ONE);
    await draw(<Form start={{ replicas: 2 }} />);
    expect(text()).toContain("Replicas");
    expect(text()).not.toMatch(/Where it runs|Anywhere|region/i);
    // What is left of the field is an empty box, which takes no part in the layout.
    const empty = [...el.querySelectorAll("div")].filter((d) => d.className.includes("empty:hidden") && !d.childNodes.length);
    expect(empty).toHaveLength(1);
  });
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

describe("with several machines", () => {
  it("starts at Anywhere, and choosing regions changes no number", async () => {
    await draw(<Form start={{ replicas: 3 }} />);
    expect(text()).toContain("Where it runs");
    expect(el.querySelector('[role="slider"], input[type="range"]')).toBeTruthy();
    await press("By region");
    expect(value.placement).toEqual({ regions: { eu: 2, us: 1 } });
    expect(text()).toContain("3 replicas of at most 10");
    // The replicas field now only says the sum and where it comes from.
    expect(text()).toContain("From the regions below: 2 in eu and 1 in us");
    expect(el.querySelector('[role="slider"], input[type="range"]')).toBeNull();
  });
  it("counts per region, and goes back to one number", async () => {
    await draw(<Form start={{ replicas: 1, placement: { regions: { eu: 1 } } }} />);
    await press("More: Replicas in us");
    expect(value.placement).toEqual({ regions: { eu: 1, us: 1 } });
    await press("Fewer: Replicas in eu");
    expect(value.placement).toEqual({ regions: { us: 1 } });
    expect(button("Fewer: Replicas in us")!.hasAttribute("data-disabled")).toBe(true); // at least one
    await press("Anywhere");
    expect(value).toEqual({ replicas: 1, placement: undefined });
  });
  it("a region no node is in stays, with its fix, until it is removed", async () => {
    await draw(<Form start={{ placement: { regions: { mars: 1, eu: 1 } } }} />);
    expect(text()).toContain("No node is in this region. Give a node this region, or remove it here.");
    await press("Remove mars");
    expect(value.placement).toEqual({ regions: { eu: 1 } });
  });
  it("only on some nodes, and never on none", async () => {
    await draw(<Form start={{ placement: { nodes: ["ampere"] } }} />);
    const boxes = [...el.querySelectorAll<HTMLInputElement>('ul[aria-label="Nodes it may run on"] input')];
    expect(boxes.map((b) => [b.checked, b.disabled])).toEqual([[false, false], [true, true]]);
    await act(async () => boxes[0]!.click());
    expect(value.placement).toEqual({ nodes: ["ampere", "server"] });
  });
});

describe("where the replicas are", () => {
  const looked = [{ node: "server", name: "server", region: "eu", ok: true, reason: "Picked" }, { node: "node_a", name: "ampere", ok: false, reason: "Not enough memory: 380 MB free, and it needs 512 MB" }];
  const replicas: ReplicaPlace[] = [
    { replica: 0, node: "server", nodeName: "server", region: "eu", state: "placed", reason: "No other replica of the service is on it.", looked },
    { replica: 1, state: "waiting", reason: "No node can take it now. ampere: not enough memory", looked: looked.slice(1) },
    { replica: 2, node: "node_a", nodeName: "ampere", state: "unreachable", reason: "x", looked: [], goneSince: new Date(Date.now() - 60_000).toISOString(), replacedAt: new Date(Date.now() + 240_000).toISOString() },
  ];
  it("says why each one is there, waits, or starts elsewhere", async () => {
    environment.mockResolvedValue({ on: true, volumes: [], services: [{ deploymentId: "dep", resourceId: "res", volumes: [], replicas }] });
    await draw(<DeploymentReplicas envId="env" deploymentId="dep" />);
    expect(text()).toContain("Waits for a node");
    expect(text()).toMatch(/Does not answer since \d\d:\d\d\. Starts elsewhere in [34]:\d\d/);
    await press("Why here? Replica 0");
    expect(text()).toContain("No other replica of the service is on it.");
    expect(text()).toContain("Not enough memory: 380 MB free, and it needs 512 MB.");
    await press("Why does it wait? Replica 1");
    expect(text()).toContain("Free memory on a node, or give the service a lower memory limit");
  });
  it("a card has one dot per replica, with the machines' names", async () => {
    await draw(<NodeDots replicas={replicas} />);
    const dots = el.querySelector('[role="img"]')!;
    expect(dots.getAttribute("aria-label")).toBe("1 on server; 1 waiting for a node; 1 on ampere, which does not answer");
    expect(dots.children).toHaveLength(3);
    await draw(<NodeDots replicas={replicas.slice(0, 1)} />);
    await vi.waitFor(() => expect(el.querySelector('[role="img"]')).toBeNull()); // it fades out first
  });
});
