// New sandbox (D455): what it sends without a choice, and what goes with the timeout.
import { QueryClientProvider } from "@tanstack/react-query";
import { MotionGlobalConfig } from "motion/react";
import { act, type ReactNode } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { queryClient } from "@/app/queryClient";
import { setSandboxesApi, type Sandbox, type SandboxesApi, type SandboxCreate, type SandboxDefaults, type SandboxSnapshot } from "./api";
import { CreateDialog } from "./CreateDialog";

vi.mock("@tanstack/react-router", async (real) => ({ ...(await real<object>()), useNavigate: () => vi.fn(), Link: ({ children }: { children: ReactNode }) => <a href="/">{children}</a> }));
(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
MotionGlobalConfig.skipAnimations = true;
globalThis.ResizeObserver ??= class {
  observe() {}
  unobserve() {}
  disconnect() {}
} as never;

const D: SandboxDefaults = { presets: [{ name: "Alpine", image: "alpine:3" }, { name: "Debian", image: "debian:13" }], image: "alpine:3", cpu: 1, memoryBytes: 2 ** 30, network: "isolated", timeoutSeconds: 1200, timeoutAction: "pause", runForever: true };
const SNAP = { id: "sbsnap_1", name: "warm", image: "alpine:3", backend: "c/microvm", cpu: 2, memoryBytes: 2 ** 31, network: "isolated", sizeBytes: 1 } as SandboxSnapshot;
let root: Root;
const defaults = vi.fn(async (_env: string) => D);
const create = vi.fn(async (_env: string, _body: SandboxCreate) => ({ id: "sbx_1" }) as Sandbox);

const show = async (p: { from?: string; node?: string } = {}) => {
  await act(async () => root.render(<QueryClientProvider client={queryClient}><CreateDialog envId="env_1" open onOpenChange={() => {}} snapshots={[SNAP]} onCreated={() => {}} {...p} /></QueryClientProvider>));
  await vi.waitFor(() => expect(document.querySelector("#sandbox-timeout")).toBeTruthy());
  await act(async () => {});
};
const $ = <T extends HTMLElement>(sel: string) => document.querySelector<T>(sel)!;
const button = (text: string) => [...document.querySelectorAll("button")].find((b) => b.textContent?.startsWith(text))!;
const click = (el: HTMLElement) => act(async () => el.click());
const type = (el: HTMLInputElement, v: string) =>
  act(async () => {
    Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!.call(el, v);
    el.dispatchEvent(new Event("input", { bubbles: true }));
  });
const sent = () => JSON.parse(JSON.stringify(create.mock.lastCall![1])) as object;

beforeEach(() => {
  queryClient.clear();
  create.mockClear();
  setSandboxesApi({ defaults, create } as unknown as SandboxesApi);
  const el = document.body.appendChild(document.createElement("div"));
  root = createRoot(el);
});
afterEach(async () => {
  await act(async () => root.unmount());
  document.body.replaceChildren();
  setSandboxesApi(null);
});

it("shows the real defaults and names none of them in the request", async () => {
  await show();
  expect($<HTMLInputElement>("#sandbox-timeout").value).toBe("20");
  expect($('[aria-label="CPU"]').textContent).toContain("1 vCPU");
  expect(button("More options").textContent).toContain("Isolated network · paused at its timeout");
  const seen = document.body.cloneNode(true) as HTMLElement;
  seen.querySelectorAll("[hidden]").forEach((e) => e.remove());
  expect(seen.textContent).not.toMatch(/sandbox\.[a-z]/); // settings' names wait behind the titles
  await click(button("Create"));
  expect(sent()).toEqual({});
});

it("sends one sandbox for two Enters", async () => {
  await show();
  await act(async () => {
    $<HTMLFormElement>("form").requestSubmit();
    $<HTMLFormElement>("form").requestSubmit();
  });
  expect(create).toHaveBeenCalledTimes(1);
});

it("refuses a timeout that is none, and takes minutes", async () => {
  await show();
  await type($("#sandbox-timeout"), "soon");
  await click(button("Create"));
  expect(create).not.toHaveBeenCalled();
  expect($('[role="alert"]').textContent).toContain("Give minutes above 0");
  await type($("#sandbox-timeout"), "90");
  await click(button("Create"));
  expect(sent()).toEqual({ timeoutSeconds: 5400 });
});

it("takes an error away with the next change, and an emptied timeout for the default", async () => {
  create.mockRejectedValueOnce(new Error("Too many sandboxes"));
  await show();
  await click(button("Create"));
  expect($('[role="alert"]').textContent).toContain("Too many sandboxes");
  await click(button("Debian"));
  expect($('[role="alert"]')).toBeNull();
  await type($("#sandbox-timeout"), "");
  await click(button("Create"));
  expect(sent()).toEqual({ image: "debian:13" });
});

it("Run forever leaves out every word about a timeout", async () => {
  await show();
  await type($("#sandbox-timeout"), "90");
  await click($("#sandbox-forever"));
  expect($<HTMLInputElement>("#sandbox-timeout").disabled).toBe(true);
  expect(button("More options").textContent).not.toContain("timeout");
  await click(button("Create"));
  expect(sent()).toEqual({ runForever: true });
});

it("a snapshot brings its own size", async () => {
  await show({ from: SNAP.id });
  expect($('[aria-label="Memory"]').textContent).toContain("2 GiB");
  await click(button("Files only"));
  await click(button("Create"));
  expect(sent()).toEqual({ snapshot: SNAP.id, filesOnly: true });
});

it("opens the fold when a node was asked for", async () => {
  defaults.mockResolvedValueOnce({ ...D, nodes: [{ id: "server", name: "Server", usable: true }, { id: "node_2", name: "berlin", usable: true }] as SandboxDefaults["nodes"] });
  await show({ node: "node_2" });
  await vi.waitFor(() => expect($('[aria-label="Node"]')?.textContent).toContain("berlin")); // it opens once the defaults are there
});
