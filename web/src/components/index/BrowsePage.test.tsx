// Browse as it is drawn over the mock: every state of a card, the sheet that
// comes back when a component changed while it was read, and an installation
// that ends in the add form.
import { QueryClientProvider } from "@tanstack/react-query";
import { MotionGlobalConfig } from "motion/react";
import React, { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { ApiError, setApi, type KildApi } from "@/api/api";
import { qk } from "@/api/queries";
import { queryClient } from "@/app/queryClient";
import { setIndexApi } from "./api";
import { BrowsePage } from "./BrowsePage";
import { createMockIndex } from "./mock";
import { ik } from "./queries";

const at = vi.hoisted(() => ({ search: {} as Record<string, string | undefined>, go: vi.fn() }));
vi.mock("@/app/router", () => ({ componentIndexRoute: { useSearch: () => at.search, useNavigate: () => at.go }, router: { navigate: vi.fn() } }));
vi.mock("@tanstack/react-router", async (real) => ({ ...(await real<object>()), useNavigate: () => vi.fn(), Link: ({ children }: { children: React.ReactNode }) => <a href="/">{children}</a> }));
vi.mock("@/screens/AddComponentDialog", () => ({ AddComponentDialog: ({ component }: { component?: string }) => (component ? <div id="add">{component}</div> : null) }));
const live = vi.hoisted(() => new Set<(ev: object) => void>());
vi.mock("@/live/LiveProvider", async (real) => {
  const { useEffect } = await import("react");
  const useTopic = (topic: string | null, on?: (ev: object) => void) =>
    useEffect(() => {
      if (topic !== "instance" || !on) return;
      live.add(on);
      return () => void live.delete(on);
    });
  return { ...(await real<object>()), useTopic, useLiveStatus: () => "open" };
});

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
MotionGlobalConfig.skipAnimations = true;
vi.setConfig({ testTimeout: 20_000 }); // longer than one wait below, so a failure says what was on screen

let el: HTMLDivElement;
let root: Root;
let mock: ReturnType<typeof createMockIndex>;

const text = () => document.body.textContent ?? "";
const until = async (ok: () => unknown) => {
  for (let i = 0; i < 300 && !ok(); i++) await act(async () => new Promise((r) => setTimeout(r, 10)));
  expect(ok(), text().slice(-800)).toBeTruthy();
};
const draw = () => act(async () => root.render(<QueryClientProvider client={queryClient}><BrowsePage /></QueryClientProvider>));
const button = (name: string) => [...document.querySelectorAll<HTMLElement>("button")].find((b) => (b.getAttribute("aria-label") ?? b.textContent) === name);
const click = async (name: string) => {
  await until(() => button(name));
  await act(async () => button(name)!.click());
};

beforeEach(() => {
  at.search = {};
  at.go.mockReset();
  queryClient.clear();
  queryClient.setQueryData(qk.session, { user: { id: "u", role: "owner" } });
  setApi({ components: async () => [], settings: async () => ({ defs: [], values: [] }) } as unknown as KildApi);
  mock = createMockIndex({ publish: ((_t: string, kind: string, id: string, payload: object) => act(() => live.forEach((on) => on({ kind, id, payload })))) as never }, { step: 1 });
  setIndexApi(mock.api);
  el = document.body.appendChild(document.createElement("div"));
  root = createRoot(el);
});
afterEach(async () => {
  await act(async () => root.unmount());
  el.remove();
  setIndexApi(null);
});

describe("BrowsePage", () => {
  it("draws each state in its card and the withdrawn versions above them", async () => {
    await draw();
    await until(() => button("Update Northgate"));
    for (const b of ["Update Relay", "Set up Brook", "Install Atoll", "Built in Caddy", "Retry Pebble Queue"]) expect(button(b), b).toBeTruthy();
    expect(button("Install Kiln")!.getAttribute("aria-disabled")).toBe("true");
    for (const t of ["Update, asks for more", "Not built for amd64", "Needs Kild 1.6.0", "Pinned to 2.0.1", "Updates 4", "Update all (2)", "Tidewatch 3.1.0 was withdrawn", "This version contains malicious code"]) expect(text(), t).toContain(t);
    expect(document.querySelectorAll("img[src^=http]")).toHaveLength(0);
  });

  it("shows the sheet again when it changed, then installs and opens the add form", async () => {
    await draw();
    await click("Install Meridian DNS");
    await until(() => text().includes("Install Meridian DNS?"));
    expect(text()).toContain("It does not ask for: root, secrets, firewall changes.");
    await click("Install");
    await until(() => text().includes("It changed since you looked"));
    expect(text()).toContain("Run other programs on this server");
    await click("Install");
    await until(() => document.querySelector("#add"));
    expect(document.querySelector("#add")!.textContent).toBe("dns/meridian");
  });

  it("asks before an update leaves the sandbox, with the same list of permissions", async () => {
    await draw();
    await click("Update Cedar DNS");
    await until(() => text().includes("Leave the sandbox"));
    expect(text()).toContain("nothing holds it to its list");
    expect(button("Allow and update")).toBeTruthy();
  });

  it("never agrees to what arrived while the sheet was open", async () => {
    const install = vi.spyOn(mock.api, "install");
    await draw();
    await click("Install Atoll");
    await until(() => text().includes("It asks for nothing beyond its own folder."));
    const l = await mock.api.list();
    vi.spyOn(mock.api, "list").mockResolvedValue({ ...l, items: l.items.map((i) => (i.name === "Atoll" ? { ...i, summary: "Changed meanwhile.", latest: { ...i.latest!, consent: "another", permissions: [{ name: "root" }] } } : i)) });
    await act(() => queryClient.invalidateQueries({ queryKey: ik.list }));
    await until(() => text().includes("Changed meanwhile."));
    expect(text()).toContain("It asks for nothing beyond its own folder.");
    await click("Install");
    await until(() => text().includes("It changed since you looked"));
    expect(text()).toContain("Control this whole server");
    expect(install).not.toHaveBeenCalled();
  });

  it("does not call a list new that it could not read again", async () => {
    vi.spyOn(mock.api, "install").mockRejectedValue(new ApiError(409, "It changed since you looked", "Look at Atoll again and confirm once more.", "review_again"));
    await draw();
    await click("Install Atoll");
    await until(() => text().includes("It asks for nothing beyond its own folder."));
    await click("Install");
    await until(() => text().includes("Look at Atoll again and confirm once more."));
    expect(text()).not.toContain("This is the new version of the list");
  });

  it("asks once more when the list is frozen", async () => {
    mock.set("frozen");
    await draw();
    await click("Install Atoll");
    await until(() => text().includes("It asks for nothing beyond its own folder."));
    await click("Install");
    await until(() => text().includes("The list may be out of date"));
    await click("Install anyway");
    await until(() => document.querySelector("#add"));
  });

  it("says that the feature is off and how to turn it on", async () => {
    mock.set("off");
    await draw();
    await until(() => text().includes("The component index is turned off"));
    expect(text()).toContain("kild config set flags.component-index true");
  });

  it("leads on when there is no index at all, which is how a server starts", async () => {
    mock.set("notReady");
    await draw();
    await until(() => text().includes("Kild's own index is not published yet"));
    expect(button("Add an index")).toBeTruthy();
    expect(button("Install from file…")).toBeTruthy();
  });

  it("survives an index that means harm, and says whose word it is", async () => {
    mock.set("hostile");
    at.search = { q: "caddyy" };
    await draw();
    await click("Install Caddy");
    await until(() => text().includes("From the index kild-official, not from Kild's"));
    expect(text()).toContain("n/caddyy");
  });

  it("opens the details a link names", async () => {
    at.search = { id: "n/northgate", index: "kild" };
    await draw();
    await until(() => text().includes("Accept connections on ports 80 and 443"));
    expect(text()).toContain("Yours keeps running until you switch.");
  });
});
