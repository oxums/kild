// The ports a service suggests (D507) come after a wait, a machine away or not.
// What somebody did meanwhile stays: a port they typed, the service they went
// to, another setting they changed.
import { QueryClientProvider } from "@tanstack/react-query";
import { act, useEffect, useState } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { setApi, type KildApi } from "@/api/api";
import type { PublicDomain } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { setPortsApi, type PortsApi, type SuggestedPorts } from "@/ports/api";
import { setPublishingApi, type PublishingApi } from "@/publishing/api";
import { Domains } from "./Domains";
import { setLocalCaApi } from "./local-ca";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const on3000: SuggestedPorts = { items: [{ port: 3000, protocol: "tcp", from: ["listening"], loopback: false, published: [] }], live: true, web: 3000, tcp: 3000, udp: 0 };
let answer: (v: SuggestedPorts) => void;
const suggested = vi.fn(() => new Promise<SuggestedPorts>((r) => { answer = r; }));

let el: HTMLDivElement;
let root: Root;
beforeEach(() => {
  el = document.createElement("div");
  document.body.append(el);
  root = createRoot(el);
  setApi({ settings: async () => ({ defs: [], values: [] }) } as unknown as KildApi);
  setPublishingApi({ get: async () => ({ via: "router", sandboxVia: "router", exposureOnly: true, publishers: [{ via: "router", kind: "router", name: "Router", enabled: true, base: "apps.example.com", problems: [] }] }) } as unknown as PublishingApi);
  setLocalCaApi({ get: async () => ({ available: false, certificateUrl: "", internalSuffixes: [], allInternal: false, plainHttpSuffixes: [], sha256: "" }) });
  setPortsApi({ suggested } as unknown as PortsApi);
  vi.stubGlobal("fetch", async () => new Response(null));
  vi.stubGlobal("ResizeObserver", class { observe() {} unobserve() {} disconnect() {} });
});
afterEach(() => {
  act(() => root.unmount());
  el.remove();
  setPublishingApi(null);
  setLocalCaApi(null);
  setPortsApi(null);
  queryClient.clear();
  vi.unstubAllGlobals();
  suggested.mockClear();
});

const settle = async () => {
  for (let i = 0; i < 6; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
};
const says = async (v: SuggestedPorts) => {
  await act(async () => answer(v));
  await settle();
};

type Settings = { domains?: PublicDomain[]; startCommand?: string };
let config: Settings;
let change: (v: Settings) => void;
/** A settings form as SchemaForm is one: a change writes all its fields, as they were when it was drawn. */
function Form({ id }: { id: string }) {
  const [v, setV] = useState<Settings>({});
  useEffect(() => {
    config = v;
    change = setV;
  }, [v]);
  return <Domains value={v.domains} onChange={(domains) => setV({ ...v, domains })} serviceName="web" servicePort={8080} envId="env_1" resourceId={id} />;
}
const show = async (id: string) => {
  await act(async () => root.render(<QueryClientProvider client={queryClient}><Form id={id} /></QueryClientProvider>));
  await settle();
};
const press = async (text: string) => {
  await act(async () => [...el.querySelectorAll("button")].find((b) => b.textContent?.trim() === text)!.click());
  await settle();
};
const port = () => el.querySelector<HTMLInputElement>('input[aria-label="Target port"]')!;
const type = (v: string) =>
  act(async () => {
    Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!.call(port(), v);
    port().dispatchEvent(new Event("input", { bubbles: true }));
  });

it("fills the port in, and leaves one that somebody typed or cleared", async () => {
  await show("res_1");
  await press("TCP proxy");
  await says(on3000);
  expect(port().value).toBe("3000");
  await press("Cancel");

  for (const typed of ["9001", ""]) {
    queryClient.removeQueries({ queryKey: ["ports-suggested"] });
    await press("TCP proxy");
    await type("9001");
    await type(typed);
    await says(on3000);
    expect(port().value).toBe(typed);
    await press("Cancel");
  }
});

it("generates one domain, and keeps what was set while it waited", async () => {
  await show("res_1");
  await press("Generate domain");
  await press("Generate domain"); // it is busy
  await act(async () => change({ ...config, startCommand: "bun start" }));
  await says(on3000);
  expect(config.domains).toHaveLength(1);
  expect(config.domains![0]).toMatchObject({ kind: "generated", targetPort: 3000 });
  expect(config.startCommand).toBe("bun start");
});

it("adds nothing to the service somebody went to while it waited", async () => {
  await show("res_1");
  await press("Generate domain");
  await show("res_2");
  await says(on3000);
  expect(config.domains).toBeUndefined();
  expect(port()).toBeNull(); // nor does it ask there
});
