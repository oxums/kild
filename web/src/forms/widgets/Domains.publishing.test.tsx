// The Generate split button (D126): the chevron lists the publishers with the
// default ticked, one that can't make names is disabled with its why, and
// picking one generates the name under its base with its via. Rows show the
// publisher's glyph.
import { QueryClientProvider } from "@tanstack/react-query";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { PublicDomain } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { setPublishingApi, type PublishingApi, type PublishingView } from "@/publishing/api";
import { putResolved } from "@/settings/store";
import { Domains } from "./Domains";
import { setLocalCaApi } from "./local-ca";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const view: PublishingView = {
  via: "router",
  sandboxVia: "router",
  exposureOnly: true,
  publishers: [
    { via: "router", kind: "router", name: "Router", enabled: true, base: "kild.localhost", problems: [] },
    { via: "cmp_cf1", kind: "cf", name: "Cloudflare", enabled: true, base: "apps.example.com", wildcard: "*.apps.example.com", problems: [] },
    { via: "cmp_ts1", kind: "ts", name: "Tailscale", enabled: true, base: "", why: "Tailscale isn't logged in: run sudo tailscale up.", problems: [] },
  ],
};
const fake = { get: async () => structuredClone(view) } as unknown as PublishingApi;

let el: HTMLDivElement;
let root: Root;
beforeEach(() => {
  el = document.createElement("div");
  document.body.append(el);
  root = createRoot(el);
  setPublishingApi(fake);
  setLocalCaApi({ get: async () => ({ available: false, certificateUrl: "", internalSuffixes: [], allInternal: false, plainHttpSuffixes: [], sha256: "" }) });
  vi.stubGlobal("fetch", async () => new Response(null));
  putResolved({ key: "ui.menu.flash", value: false, source: "override", ref: { scope: "user" } }); // run the pick at once
  Element.prototype.scrollIntoView ??= () => {}; // jsdom has none; the menu keeps its active row in view
});
afterEach(() => {
  act(() => root.unmount());
  el.remove();
  setPublishingApi(null);
  setLocalCaApi(null);
  queryClient.clear();
  vi.unstubAllGlobals();
});

const show = async (value: PublicDomain[], onChange = vi.fn()) => {
  await act(async () => root.render(<QueryClientProvider client={queryClient}><Domains value={value} onChange={onChange} serviceName="web" envId="env_1" /></QueryClientProvider>));
  for (let i = 0; i < 5; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
  return onChange;
};
const openSplit = async () => {
  const chevron = el.querySelector<HTMLButtonElement>('[aria-label="Generate through another publisher"]')!;
  expect(chevron).toBeTruthy();
  await act(async () => chevron.dispatchEvent(new KeyboardEvent("keydown", { key: "ArrowDown", bubbles: true })));
  return [...document.body.querySelectorAll<HTMLElement>("[role=menuitemcheckbox],[role=menuitem]")];
};

describe("Generate through a publisher", () => {
  it("lists the publishers, the default ticked, one that can't make names disabled with why", async () => {
    await show([]);
    const rows = await openSplit();
    expect(rows.map((r) => r.textContent?.trim())).toEqual(["Router (default)", "Cloudflare", "Tailscale"]);
    expect(rows[0]!.getAttribute("aria-checked")).toBe("true");
    expect(rows[1]!.getAttribute("aria-checked")).toBe("false");
    expect(rows[2]!.getAttribute("aria-disabled")).toBe("true");
    // the disabled row's reason (shown on hover) is the publisher's why
    await act(async () => rows[2]!.dispatchEvent(new MouseEvent("pointermove", { bubbles: true })));
    expect(document.body.textContent).toContain("Tailscale isn't logged in: run sudo tailscale up.");
  });

  it("generates under the picked publisher's base, with its via", async () => {
    const onChange = await show([]);
    const rows = await openSplit();
    await act(async () => rows[1]!.click());
    const added = onChange.mock.calls.at(-1)![0] as PublicDomain[];
    expect(added).toHaveLength(1);
    expect(added[0]).toMatchObject({ kind: "generated", via: "cmp_cf1" });
    expect(added[0]!.host).toMatch(/^web-[a-z0-9]+\.apps\.example\.com$/);
  });

  it("Generate domain uses the default publisher", async () => {
    const onChange = await show([]);
    const gen = [...el.querySelectorAll("button")].find((b) => b.textContent?.trim() === "Generate domain")!;
    await act(async () => gen.click());
    expect((onChange.mock.calls.at(-1)![0] as PublicDomain[])[0]).toMatchObject({ via: "router", host: expect.stringMatching(/\.kild\.localhost$/) });
  });

  it("shows the publisher glyph only for rows not on the plain router", async () => {
    await show([
      { kind: "generated", host: "web-ab12.apps.example.com", via: "cmp_cf1" },
      { kind: "generated", host: "web-cd34.kild.localhost" },
    ]);
    expect([...el.querySelectorAll("[data-publisher]")].map((x) => x.getAttribute("data-publisher"))).toEqual(["cf"]);
  });
});
