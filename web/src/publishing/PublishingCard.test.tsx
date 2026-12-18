// Settings › Networking › Publishing against the ?mock=1 backend (./mock.ts):
// the default's tab and preview, Cloudflare's checks with the foreign * record
// and its replace confirm, Tailscale's certificate budget, Use it, and the
// stale banner's dry run then staging.
import { QueryClientProvider } from "@tanstack/react-query";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { qk } from "@/api/queries";
import { queryClient } from "@/app/queryClient";
import { putResolved } from "@/settings/store";
import { publishingApi, setPublishingApi } from "./api";
import { mockPublishingApi, resetPublishingMock } from "./mock";
import { PublishingCard } from "./PublishingCard";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

let el: HTMLDivElement;
let root: Root;
const set = (key: string, value: unknown) => putResolved({ key, value, source: "override", ref: { scope: "user" } });

beforeEach(() => {
  el = document.createElement("div");
  document.body.append(el);
  root = createRoot(el);
  resetPublishingMock();
  setPublishingApi(mockPublishingApi(0));
  set("ui.mock.latency_min", 0);
  set("ui.mock.latency_max", 0);
  set("ui.danger.skip_confirm", true);
  queryClient.setQueryData(qk.session, { user: { id: "usr_1", role: "owner" }, setupComplete: true });
  vi.stubGlobal("fetch", async () => new Response("{}", { status: 500 }));
});
afterEach(() => {
  act(() => root.unmount());
  el.remove();
  setPublishingApi(null);
  queryClient.clear();
  vi.unstubAllGlobals();
});

const settle = async () => {
  for (let i = 0; i < 8; i++) await act(async () => new Promise((r) => setTimeout(r, 5)));
};
/** Waits (up to 3 s, for a busy machine) until ok() holds. */
const until = async (ok: () => boolean) => {
  for (let i = 0; i < 150 && !ok(); i++) await act(async () => new Promise((r) => setTimeout(r, 20)));
};
const show = async (scope?: string) => {
  await act(async () => root.render(<QueryClientProvider client={queryClient}><PublishingCard scope={scope} onScopeChange={() => {}} /></QueryClientProvider>));
  await until(() => !!el.querySelector("[role=radiogroup]"));
};
const byText = (text: string, sel = "button") => [...document.body.querySelectorAll<HTMLElement>(sel)].find((b) => b.textContent?.trim() === text || b.getAttribute("aria-label") === text);
const click = async (b: HTMLElement | undefined) => {
  expect(b).toBeTruthy();
  await act(async () => b!.click());
  await settle();
};
/** Picks a publisher's tab and waits for the old panel's exit (its buttons are still in the DOM while it fades). */
const tab = async (name: string) => {
  await click(byText(name, "[role=radio]"));
  await until(() => [...el.querySelectorAll("button")].filter((x) => x.textContent?.trim() === "Check").length === 1);
};

describe("the publishing card", () => {
  it("opens on the default (the router) with the names it makes", async () => {
    await show();
    expect(byText("Router", "[role=radio]")?.getAttribute("aria-checked")).toBe("true");
    expect(el.textContent).toContain("New services get https://web-ab12.kild.localhost");
    expect(byText("In use")).toBeTruthy();
  });

  it("checks Cloudflare, shows the * record it didn't make and replaces it after the confirm", async () => {
    await show();
    await tab("Cloudflare Tunnel");
    expect(el.textContent).toContain("With it, new services get https://web-ab12.apps.example.com");
    await click(byText("Check"));
    await until(() => !!el.querySelector("[data-check=wildcard_record]"));
    const foreign = el.querySelector("[data-check=wildcard_record]");
    expect(foreign?.getAttribute("data-state")).toBe("warn");
    expect(foreign?.textContent).toContain("203.0.113.7");
    expect(el.querySelector("[data-check=certificate]")?.getAttribute("data-state")).toBe("ok");
    expect(el.textContent).not.toContain("I have a certificate"); // only when Kild can't tell
    await click(byText("Replace record…"));
    await until(() => el.querySelector("[data-check=wildcard_record]")?.getAttribute("data-state") === "ok");
    expect(el.querySelector("[data-check=wildcard_record]")?.getAttribute("data-state")).toBe("ok");
    expect(byText("Replace record…")).toBeUndefined();
  });

  it("makes Cloudflare the default with Use it", async () => {
    await show();
    await tab("Cloudflare Tunnel");
    await click(byText("Use it"));
    await until(() => !!byText("In use"));
    expect(byText("In use")).toBeTruthy();
    expect(el.textContent).toContain("New services get https://web-ab12.apps.example.com");
    expect((await publishingApi.get({})).via).toBe("cmp_cf1");
  });

  it("shows Tailscale's weekly certificate budget in plain words", async () => {
    await show();
    await tab("Tailscale");
    expect(el.textContent).toContain("tail4c2e.ts.net");
    expect(el.textContent).toContain("41 of 50 new certificates this week; 9 left.");
    expect(el.querySelector("meter")?.getAttribute("value")).toBe("41");
  });

  it("moves stale generated domains: a dry run first, then staging", async () => {
    await publishingApi.set({ via: "cmp_cf1" });
    await show("environment:env_prod");
    expect(el.textContent).toContain("3 generated domains are still on kild.localhost");
    await click(byText("Move…"));
    await until(() => !!document.body.textContent?.includes("web-k3f9.apps.example.com"));
    expect(document.body.textContent).toContain("web-k3f9.apps.example.com");
    await click(byText("Stage 3 moves"));
    await until(() => !el.textContent?.includes("still on"));
    expect((await publishingApi.get({ environmentId: "env_prod" })).stale).toBeUndefined();
  });
});
