// D153: a custom domain one label under a publisher's wildcard is served at
// once (no DNS step); a generated domain's subdomain is editable with its base
// as a fixed suffix; a new name is checked against the instance and a taken
// one can't be saved.
import { QueryClientProvider } from "@tanstack/react-query";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { setApi, type DomainAvailability, type KildApi } from "@/api/api";
import type { PublicDomain } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { setPublishingApi, type PublishingApi, type PublishingView } from "@/publishing/api";
import { putResolved } from "@/settings/store";
import { Domains } from "./Domains";
import { setLocalCaApi } from "./local-ca";

vi.mock("@/ui/confirm", () => ({ confirm: vi.fn(async () => true) }));

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const view: PublishingView = {
  via: "router",
  sandboxVia: "router",
  exposureOnly: true,
  publishers: [{ via: "router", kind: "router", name: "Router", enabled: true, base: "apps.example.com", problems: [] }],
};

const checkDomainDns = vi.fn(async () => ({ ready: false, message: "no record yet" }));
const checkDomainAvailable = vi.fn(async (host: string): Promise<DomainAvailability> =>
  host.startsWith("taken.") ? { host, available: false, code: "taken", message: `${host} already belongs to “api” in this environment.` } : { host, available: true },
);

let el: HTMLDivElement;
let root: Root;
beforeEach(() => {
  el = document.createElement("div");
  document.body.append(el);
  root = createRoot(el);
  // The DNS steps' SettingText loads every setting definition once.
  setApi({ checkDomainDns, checkDomainAvailable, settings: async () => ({ defs: [], values: [] }) } as unknown as KildApi);
  setPublishingApi({ get: async () => structuredClone(view) } as unknown as PublishingApi);
  setLocalCaApi({ get: async () => ({ available: false, certificateUrl: "", internalSuffixes: [], allInternal: false, plainHttpSuffixes: [], sha256: "" }) });
  vi.stubGlobal("fetch", async () => new Response(null));
  // jsdom has no ResizeObserver; the DNS steps' AutoHeight observes its content.
  vi.stubGlobal("ResizeObserver", class { observe() {} unobserve() {} disconnect() {} });
  putResolved({ key: "ui.forms.domains.check_debounce", value: 0, source: "override", ref: { scope: "user" } });
});
afterEach(() => {
  act(() => root.unmount());
  el.remove();
  setPublishingApi(null);
  setLocalCaApi(null);
  queryClient.clear();
  vi.unstubAllGlobals();
  checkDomainDns.mockClear();
  checkDomainAvailable.mockClear();
});

const settle = async () => {
  for (let i = 0; i < 6; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
};
const show = async (value: PublicDomain[], onChange = vi.fn()) => {
  await act(async () => root.render(<QueryClientProvider client={queryClient}><Domains value={value} onChange={onChange} serviceName="web" envId="env_1" resourceId="res_1" /></QueryClientProvider>));
  await settle();
  return onChange;
};
const button = (text: string) => [...el.querySelectorAll("button")].find((b) => b.textContent?.trim() === text || b.getAttribute("aria-label") === text)!;
const type = async (input: HTMLInputElement, v: string) => {
  const set = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!;
  await act(async () => {
    set.call(input, v);
    input.dispatchEvent(new Event("input", { bubbles: true }));
  });
  await settle();
};

describe("custom domains under a wildcard (D153)", () => {
  it("are served at once, with no DNS step", async () => {
    await show([
      { kind: "generated", host: "web-ab12.apps.example.com" },
      { kind: "custom", host: "shop.apps.example.com" },
    ]);
    expect(el.textContent).toContain("via *.apps.example.com");
    expect(el.textContent).not.toContain("DNS records");
    expect(checkDomainDns).not.toHaveBeenCalled();
  });

  it("still wait for DNS when two levels deep", async () => {
    await show([
      { kind: "generated", host: "web-ab12.apps.example.com" },
      { kind: "custom", host: "a.b.apps.example.com" },
    ]);
    expect(el.textContent).toContain("DNS records");
  });

  it("say so while typing, and a taken name can't be added", async () => {
    const onChange = await show([]);
    await act(async () => button("Custom domain").click());
    const input = el.querySelector<HTMLInputElement>('input[aria-label="Domain"]')!;
    await type(input, "Shop.apps.example.com");
    expect(el.textContent).toContain("no DNS record needed");
    await type(input, "taken.apps.example.com");
    expect(el.textContent).toContain("already belongs to “api”");
    await act(async () => button("Add").click());
    await settle();
    expect(onChange).not.toHaveBeenCalled();
  });
});

describe("editing a generated domain", () => {
  it("edits the subdomain, keeps the base, and checks the new name", async () => {
    const onChange = await show([{ kind: "generated", host: "web-ab12.apps.example.com", via: "router" }]);
    await act(async () => button("Edit").click());
    const input = el.querySelector<HTMLInputElement>('input[aria-label="Subdomain"]')!;
    expect(input.value).toBe("web-ab12");
    expect(el.textContent).toContain(".apps.example.com");
    await type(input, "Bad_Name-");
    expect(el.textContent).toContain("Can't end with");
    await type(input, "taken");
    expect(checkDomainAvailable).toHaveBeenCalledWith("taken.apps.example.com", { environmentId: "env_1", resourceId: "res_1" });
    expect(el.textContent).toContain("already belongs to");
    await type(input, "shop");
    await act(async () => button("Save").click());
    await settle();
    expect(onChange.mock.calls.at(-1)![0]).toEqual([{ kind: "generated", host: "shop.apps.example.com", via: "router" }]);
  });
});
