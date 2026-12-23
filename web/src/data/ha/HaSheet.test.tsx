// The wizard, the promotion and the section as they are drawn: what blocks the
// last button, that nobody promotes past a machine that may still run, and
// where the crown stands.
import { QueryClientProvider } from "@tanstack/react-query";
import { MotionGlobalConfig } from "motion/react";
import { act, type ReactNode } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";
import { ApiError } from "@/api/api";
import { qk } from "@/api/queries";
import type { Resource } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { dk } from "../queries";
import { openHa, setHaUi } from "../store";
import { Availability } from "./Availability";
import { HaHost } from "./HaHost";
import { setHaApi, type HaApi, type HaMember, type HaPlan, type HaState } from "./ha-logic";

vi.mock("@/live/LiveProvider", async (real) => ({ ...(await real<object>()), useTopic: () => {}, useLiveStatus: () => "open" }));
vi.mock("@/settings/store", async (real) => ({ ...(await real<object>()), ensureAllDefs: async () => {} }));
vi.mock("@/nodes/placement-queries", async (real) => ({ ...(await real<object>()), usePlacementOptions: () => ({ data: undefined }) }));
(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
MotionGlobalConfig.skipAnimations = true;
vi.setConfig({ testTimeout: 30_000 }); // longer than soon() waits, so that a failure says what was missing
// The host loads them on first use, which takes longer than a test on a busy machine.
beforeAll(() => Promise.all([import("./HaSheet"), import("./HaDialogs")]), 60_000);

const at = new Date().toISOString();
const base = { enabled: true, synchronous: false, voters: [], needed: 0, watchdog: false, failsafe: false, maxLagBytes: 2 ** 20, failover: null, op: null, last: null, certificates: null, revert: null, at };
const single: HaState = { ...base, group: false, members: [], offer: { level: "automatic", machines: 3, replicas: 1, most: 2, synchronous: false, why: "3 machines: it fails over by itself." } };
const member = (n: number, p: Partial<HaMember> = {}): HaMember => ({ id: `m${n}`, name: `shop-db-${n}`, node: `n${n}`, nodeName: `rack-${n}`, nodeGone: false, role: "replica", state: "streaming", lagBytes: 0, sync: false, volume: `v${n}`, waits: false, ...p });
const well: HaState = {
  ...base, group: true, offer: null, level: "manual", health: "ok", headline: "Healthy", detail: "When the primary's machine dies, you press Promote.", primary: "m1", needed: 1, writeAddress: "shop-db.internal:5432", readAddress: "shop-db-ro.internal:5432",
  members: [member(1, { role: "primary", state: "running", lagBytes: null }), member(2)], voters: [{ id: "w", name: "vote", node: "n1", nodeName: "rack-1", ok: true }], revert: { allowed: true, until: null, volumes: ["shop-db-2"] },
};
const down: HaState = { ...well, health: "down", headline: "No primary: writes fail", detail: "", primary: undefined, members: [member(1, { state: "silent", nodeGone: true, lagBytes: null }), member(2, { lagBytes: 12 * 2 ** 20 })] };
const plan: HaPlan = { level: "automatic", image: "img", sizeBytes: 2 ** 30, restarts: true, findings: [], members: [{ node: "n1", nodeName: "rack-1" }, { node: "n2", nodeName: "rack-2" }], voters: [] };
const db = { id: "m1", name: "shop-db", kind: "database", volumes: [], references: [], ha: { of: "m1", part: "database" } } as unknown as Resource;

let el: HTMLDivElement;
let root: Root;
let current: HaState;
const send = vi.fn<HaApi["act"]>();
const button = (text: string) => [...document.querySelectorAll("button")].find((b) => b.textContent?.trim() === text)!;
const soon = (check: () => void) => vi.waitFor(async () => {
  await act(async () => new Promise((r) => setTimeout(r, 0)));
  check();
}, 10_000);
const has = (text: string) => soon(() => expect(document.body.textContent).toContain(text));
const click = (b: HTMLElement) => act(async () => b.click());
const draw = (node: ReactNode) => act(async () => root.render(<QueryClientProvider client={queryClient}>{node}</QueryClientProvider>));

beforeEach(() => {
  queryClient.clear();
  queryClient.setQueryData(qk.env("e1"), { resources: [db] });
  send.mockReset();
  setHaApi({ state: async () => current, act: send });
  el = document.createElement("div");
  document.body.append(el);
  root = createRoot(el);
});
afterEach(async () => {
  await act(async () => (setHaUi({ open: null }), root.unmount()));
  el.remove();
  setHaApi(null);
});

describe("the wizard", () => {
  const last = async (p: HaPlan) => {
    current = single;
    send.mockImplementation(async (_, input) => ({ plan: input.action === "plan" ? p : null, state: current }));
    openHa("e1", "m1", "wizard");
    await draw(<HaHost />);
    await has("Copies besides the primary");
    expect(send).not.toHaveBeenCalled(); // the check starts the group's image, so only the last page asks for it
    await click(button("What happens"));
    await has("rack-2");
  };
  it("does not go on past a finding that blocks", async () => {
    await last({ ...plan, findings: [{ code: "extensions_missing", what: "The group's image lacks postgis", why: "The database uses that.", fix: "Build an image with it.", blocks: true }] });
    expect(document.body.textContent).toContain("The group's image lacks postgis");
    expect(document.body.textContent).toContain("Build an image with it.");
    expect(button("Make it highly available").disabled).toBe(true);
  });
  it("sends what was chosen, with the name", async () => {
    await last({ ...plan, findings: [{ code: "image_unchecked", what: "The group's image is not here yet", why: "", fix: "", blocks: false }] });
    await soon(() => expect(button("Make it highly available").disabled).toBe(false));
    await click(button("Make it highly available"));
    await soon(() => expect(send).toHaveBeenLastCalledWith("m1", { action: "convert", replicas: 1, synchronous: false, confirm: "shop-db" }));
  });
});

describe("promoting", () => {
  it("wants to hear that the machine is off, and the name", async () => {
    current = down;
    send.mockImplementation(async (_, input) => {
      if (!input.machineIsOff) throw new ApiError(409, "Is rack-1 really off?", "Kild can't reach it. Fix: Switch it off.", "still_on");
      if (input.confirm !== "shop-db") throw new ApiError(428, "Type the database's name to confirm", 'shop-db-2 becomes the primary. It lacked 12.0 MiB of the log. Fix: Send confirm: "shop-db" (CLI: --yes).', "confirm_mismatch");
      return { plan: null, state: well };
    });
    openHa("e1", "m1", "promote");
    await draw(<HaHost />);
    await has("I switched rack-1 off, or cut its power");
    const name = document.querySelector<HTMLInputElement>("form input:not([type=radio]):not([type=checkbox])")!;
    await act(async () => {
      Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!.call(name, "shop-db");
      name.dispatchEvent(new Event("input", { bubbles: true }));
    });
    expect(button("Promote").disabled).toBe(true); // the name alone is not enough
    await click(document.querySelector<HTMLElement>("form input[type=checkbox], form [role=checkbox]")!);
    await has("It lacked 12.0 MiB of the log.");
    await soon(() => expect(button("Promote").disabled).toBe(false));
    expect(send.mock.calls.some(([, x]) => x.confirm)).toBe(false);
    await click(button("Promote"));
    await soon(() => expect(send).toHaveBeenLastCalledWith("m1", { action: "promote", to: undefined, machineIsOff: true, confirm: "shop-db" }));
  });
  it("offers to switch over when the primary answers", async () => {
    current = down;
    send.mockRejectedValue(new ApiError(409, "shop-db-1 is the primary and answers", "It could make two. Fix: Switch over.", "primary_answers"));
    openHa("e1", "m1", "promote");
    await draw(<HaHost />);
    await has("Switch over instead");
    expect(button("Promote").disabled).toBe(true);
    current = well;
    send.mockReturnValueOnce(new Promise(() => {})); // asked again, and no answer yet: the button stays
    await act(async () => queryClient.setQueryData(dk.ha("m1"), well));
    await soon(() => expect(send).toHaveBeenCalledTimes(2));
    await click(button("Switch over instead"));
    await has("Switch shop-db over?");
  });
});

describe("the section", () => {
  it("moves the crown and leaves the rows where they are", async () => {
    current = well;
    await draw(<Availability envId="e1" resource={db} />);
    await has("shop-db-ro.internal:5432");
    const rows = () => [...document.querySelectorAll("ul[aria-label=Members] > li")].map((li) => li.textContent?.match(/shop-db-\d/)?.[0]);
    const crown = () => document.querySelector("[data-crown]")?.getAttribute("data-crown");
    expect([rows(), crown()]).toEqual([["shop-db-1", "shop-db-2"], "0"]);
    await act(async () => queryClient.setQueryData(dk.ha("m1"), down));
    await soon(() => expect(crown()).toBe("-1"));
    expect(document.querySelector("[role=alert]")?.textContent).toContain("No primary");
    expect(button("Promote…")).toBeDefined();
    // Now the second one, which the server lists first.
    await act(async () => queryClient.setQueryData(dk.ha("m1"), { ...well, primary: "m2", members: [member(2, { role: "primary", state: "running", lagBytes: null }), member(1)] }));
    await soon(() => expect(crown()).toBe("1"));
    expect(rows()).toEqual(["shop-db-1", "shop-db-2"]);
    expect(document.querySelector("output")?.textContent).toBe("shop-db-2 is the primary");
  });
});
