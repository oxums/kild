// A sandbox's Ports tab and its publisher (D126): the add form's "Publish via"
// sends the picked via (nothing for the default), each row shows its
// publisher's glyph, and the row menu's "Publish via ▸" re-exposes the port
// through another publisher (it asks first: the URL changes).
import { QueryClientProvider } from "@tanstack/react-query";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { queryClient } from "@/app/queryClient";
import { setPublishingApi, type PublishingApi, type PublishingView } from "@/publishing/api";
import type { Publishers } from "@/publishing/hooks";
import { putResolved } from "@/settings/store";
import type { MenuEntry } from "@/ui/menu-types";
import { setSandboxesApi, type PortExpose, type Sandbox, type SandboxesApi, type SandboxPort } from "./api";
import { portMenu, PortsView } from "./PortsView";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const view: PublishingView = {
  via: "router",
  sandboxVia: "cmp_cf1",
  exposureOnly: true,
  publishers: [
    { via: "router", kind: "router", name: "Router", enabled: true, base: "kild.localhost", problems: [] },
    { via: "cmp_cf1", kind: "cf", name: "Cloudflare", enabled: true, base: "apps.example.com", problems: [] },
    { via: "cmp_ts1", kind: "ts", name: "Tailscale", enabled: true, base: "", why: "It has no API credentials.", problems: [] },
  ],
};
const pubs: Publishers = { loaded: true, settled: true, publishers: view.publishers!, via: "router", sandboxVia: "cmp_cf1", base: "kild.localhost" };
const port = (n: number, extra: Partial<SandboxPort> = {}): SandboxPort => ({ port: n, host: `${n}-sb-1.kild.localhost`, url: `https://${n}-sb-1.kild.localhost`, public: false, state: "ready", router: "n/caddy", createdAt: "", ...extra });
const sb = (ports: SandboxPort[]) => ({ id: "sb_1", environmentId: "env_1", state: "running", network: "isolated", ports }) as unknown as Sandbox;

let el: HTMLDivElement;
let root: Root;
let exposed: PortExpose[];
beforeEach(() => {
  el = document.createElement("div");
  document.body.append(el);
  root = createRoot(el);
  exposed = [];
  setPublishingApi({ get: async () => structuredClone(view) } as unknown as PublishingApi);
  setSandboxesApi({
    ports: async () => ({ items: [], accessToken: "tok", max: 10, defaultPublic: false }),
    listening: async () => [],
    expose: async (_id: string, b: PortExpose) => {
      exposed.push(b);
      const base = b.via === "cmp_cf1" ? "apps.example.com" : "kild.localhost";
      return { ...port(b.port, { host: `${b.port}-sb-1.${base}`, url: `https://${b.port}-sb-1.${base}`, via: b.via }), accessToken: "tok", openUrl: "" };
    },
  } as unknown as SandboxesApi);
  putResolved({ key: "ui.danger.skip_confirm", value: true, source: "override", ref: { scope: "user" } });
});
afterEach(() => {
  act(() => root.unmount());
  el.remove();
  setPublishingApi(null);
  setSandboxesApi(null);
  queryClient.clear();
  vi.unstubAllGlobals();
});

const show = async (s: Sandbox) => {
  await act(async () => root.render(<QueryClientProvider client={queryClient}><PortsView s={s} /></QueryClientProvider>));
  for (let i = 0; i < 6; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
};

describe("ports and their publisher", () => {
  it("has a Publish via select in the add form, and a glyph per row", async () => {
    await show(sb([port(3000), port(8000, { host: "8000-sb-1.apps.example.com", url: "https://8000-sb-1.apps.example.com", via: "cmp_cf1" })]));
    expect(el.querySelector('[aria-label="Publish via"]')).toBeTruthy();
    expect(el.querySelector('[aria-label="Publish via"]')!.textContent).toContain("Cloudflare"); // net.publish.sandbox_ports here
    expect([...el.querySelectorAll("[data-publisher]")].map((x) => x.getAttribute("data-publisher"))).toEqual(["router", "cf"]);
  });

  it("sends no via for the default", async () => {
    await show(sb([]));
    const input = el.querySelector<HTMLInputElement>('input[aria-label="Port"]')!;
    await act(async () => {
      const set = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!;
      set.call(input, "5173");
      input.dispatchEvent(new Event("input", { bubbles: true }));
    });
    const expose = [...el.querySelectorAll("button")].find((b) => b.textContent?.trim() === "Expose")!;
    await act(async () => expose.click());
    for (let i = 0; i < 4; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
    expect(exposed).toEqual([{ port: 5173, domain: undefined, public: false }]);
  });

  it("the row menu moves a port to another publisher", async () => {
    const p = port(3000);
    const menu = portMenu(sb([p]), p, "tok", pubs);
    const sub = menu.find((e): e is Extract<MenuEntry, { kind: "submenu" }> => e.kind === "submenu" && e.label === "Publish via")!;
    expect(sub).toBeTruthy();
    const items = sub.items as Extract<MenuEntry, { kind: "item" }>[];
    expect(items.map((i) => [i.label, !!i.checked, i.disabled])).toEqual([
      ["Router", true, "Already published through it"],
      ["Cloudflare", false, false],
      ["Tailscale", false, "It has no API credentials."],
    ]);
    await act(async () => items[1]!.onSelect());
    for (let i = 0; i < 4; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
    expect(exposed).toEqual([{ port: 3000, domain: undefined, public: false, via: "cmp_cf1" }]);
  });
});
