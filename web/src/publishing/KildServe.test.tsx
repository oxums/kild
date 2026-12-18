// "Kild itself" in Settings › Networking › Publishing (./KildServe.tsx)
// against the ?mock=1 backend (./kildMock.ts): the switch reveals the name
// picker with the suggested name, a taken name is refused before anything is
// saved, serving shows the address and the Live pill, and turning it off
// brings the row back.
import { QueryClientProvider } from "@tanstack/react-query";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it } from "vitest";
import { qk } from "@/api/queries";
import { queryClient } from "@/app/queryClient";
import { putResolved } from "@/settings/store";
import { setKildApi } from "./kild";
import { mockKildApi, resetKildMock } from "./kildMock";
import { KildServeSection } from "./KildServe";
import { resetPublishingMock } from "./mock";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

let el: HTMLDivElement;
let root: Root;
const set = (key: string, value: unknown) => putResolved({ key, value, source: "override", ref: { scope: "user" } });
const until = async (ok: () => boolean) => {
  for (let i = 0; i < 150 && !ok(); i++) await act(async () => new Promise((r) => setTimeout(r, 20)));
};
const row = () => el.querySelector<HTMLElement>("[data-kild-via]")!; // the first exposure: Cloudflare Tunnel
const button = (text: string) => [...row().querySelectorAll("button")].find((b) => b.textContent?.trim() === text || b.getAttribute("aria-label") === text);
const name = () => row().querySelector<HTMLInputElement>('input[aria-label^="Kild"]'); // not the switch's hidden checkbox
const type = async (value: string) => {
  const input = name()!;
  await act(async () => {
    Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!.call(input, value);
    input.dispatchEvent(new Event("input", { bubbles: true }));
  });
};
const show = async (role: string) => {
  queryClient.setQueryData(qk.session, { user: { id: "usr_1", role }, setupComplete: true });
  await act(async () => root.render(<QueryClientProvider client={queryClient}><KildServeSection /></QueryClientProvider>));
};

beforeEach(() => {
  el = document.createElement("div");
  document.body.append(el);
  root = createRoot(el);
  resetPublishingMock();
  resetKildMock();
  setKildApi(mockKildApi(0));
  for (const k of ["ui.mock.latency_min", "ui.mock.latency_max", "ui.publishing.kild_check_debounce"]) set(k, 0);
  set("ui.danger.skip_confirm", true);
});
afterEach(() => {
  act(() => root.unmount());
  el.remove();
  setKildApi(null);
  queryClient.clear();
});

describe("Kild itself", () => {
  it("is for admins only", async () => {
    await show("user");
    expect(el.textContent).toBe("");
  });

  it("picks a name, refuses a taken one, serves Kild there and turns it off", async () => {
    await show("owner");
    await until(() => !!el.querySelector("[data-kild-via]"));
    expect(row().textContent).toContain("Also serve Kild through Cloudflare Tunnel");
    expect(row().getAttribute("data-state")).toBe("off");

    await act(async () => row().querySelector<HTMLElement>("[role=switch]")!.click());
    await until(() => !!name());
    expect(name()!.value).toBe("kild"); // the suggested name, under the wildcard
    await until(() => row().textContent!.includes("can be used"));

    await type("web");
    await until(() => !!row().querySelector("[role=alert]"));
    expect(row().querySelector("[role=alert]")!.textContent).toContain("already published");
    expect(button("Serve Kild here…")!.disabled).toBe(true);

    await type("kild");
    await until(() => button("Serve Kild here…")?.disabled === false);
    await act(async () => button("Serve Kild here…")!.click());
    await until(() => row().getAttribute("data-state") === "ready");
    expect(row().querySelector("code")!.textContent).toMatch(/^https:\/\/kild\./);
    expect(row().textContent).toContain("Live");
    expect(row().textContent).toContain("Put Cloudflare Access in front of it");

    await act(async () => row().querySelector<HTMLElement>("[role=switch]")!.click());
    await until(() => row().getAttribute("data-state") === "off");
    await until(() => !row().querySelector("code")); // the address leaves with its exit animation
    expect(row().querySelector("code")).toBeNull();
  });
});
