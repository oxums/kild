// The sign-in section of the Instances page: the switch is there in every
// state and needs no answer from the main instance, and a cut-off names what
// it ends.
import { QueryClientProvider } from "@tanstack/react-query";
import { MotionGlobalConfig } from "motion/react";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { setApi, type KildApi } from "@/api/api";
import { queryClient } from "@/app/queryClient";
import { router } from "@/app/router";
import { ConfirmHost } from "@/ui/confirm";
import { setPeersApi, type PeersApi } from "../api";
import { createMockPeers } from "../mock";
import { setSignInApi, type SignInApi } from "./api";
import { createMockSignIn } from "./mock";
import { signOutElsewhere } from "./ops";
import { SignInSection } from "./Section";

vi.mock("@/app/router", () => ({ router: { navigate: vi.fn() } }));
(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
MotionGlobalConfig.skipAnimations = true;

let el: HTMLDivElement;
let root: Root;
let api: SignInApi;
const enterCode = vi.fn();
const text = () => document.body.textContent ?? "";
const settle = async () => {
  for (let i = 0; i < 8; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
};
/** The page's section as ?signin=<show> shows it. */
const draw = async (show: string, change: Partial<SignInApi> = {}) => {
  const { list } = createMockPeers({ latency: 0 });
  api = { ...createMockSignIn({ show, latency: 0, list }).api, ...change };
  setSignInApi(api);
  setPeersApi({ list: async () => list } as unknown as PeersApi);
  const main = await api.main();
  act(() => root.unmount());
  queryClient.clear();
  root = createRoot(el);
  await act(async () =>
    root.render(
      <QueryClientProvider client={queryClient}>
        <SignInSection items={list.items} a={{ main, issuing: show === "issue", offer: vi.fn(), people: vi.fn(), enterCode }} />
        <ConfirmHost />
      </QueryClientProvider>,
    ),
  );
  await settle();
};
const button = (label: string) => [...document.querySelectorAll("button")].find((b) => b.textContent?.trim() === label)!;
const theSwitch = () => document.querySelector<HTMLElement>("[role=switch]")!;
const click = async (b: HTMLElement) => {
  await act(async () => b.click());
  await settle();
};

beforeEach(() => {
  vi.stubGlobal("ResizeObserver", class { observe() {} disconnect() {} });
  setApi({ settings: async () => ({ defs: [], values: [] }) } as unknown as KildApi);
  enterCode.mockClear();
  el = document.body.appendChild(document.createElement("div"));
  root = createRoot(el);
});
afterEach(() => {
  act(() => root.unmount());
  el.remove();
  setSignInApi(null);
  setPeersApi(null);
  vi.unstubAllGlobals();
});

it("TestSwitchOffAlone: one click, no question, also while the main instance is silent", async () => {
  await draw("silent");
  expect(text()).toContain("Shop EU has been silent since");
  expect(theSwitch().getAttribute("aria-checked")).toBe("true");
  const off = vi.spyOn(api, "off");
  await click(theSwitch());
  expect(off).toHaveBeenCalledTimes(1);
  expect(document.querySelector("[role=dialog]")).toBeNull();
  expect(text()).toContain("Signing in through Shop EU is off");
  expect(theSwitch().getAttribute("aria-checked")).toBe("false"); // the same place, the other way round
});

it("TestSwitchOffOwnSession: asks first when it signs you out", async () => {
  await draw("you");
  const off = vi.spyOn(api, "off");
  await click(theSwitch());
  expect(text()).toContain("Your own session came through Shop EU");
  expect(off).not.toHaveBeenCalled();
  await click(button("Cancel"));
  expect(off).not.toHaveBeenCalled();
});

it("a cut-off names what ends before it does, and is there in every state but its own", async () => {
  await draw("on");
  const cut = vi.spyOn(api, "cutOff");
  await click(button("Cut off…"));
  expect(text()).toContain("This ends 3 sessions, 2 access tokens, terminal links and tunnels made in them and 4 accesses of other Kilds' Instances pages, at once.");
  expect(cut).not.toHaveBeenCalled();
  await click(button("Cut off"));
  expect(cut).toHaveBeenCalledTimes(1);
  expect(text()).toContain("Shop EU was cut off");
  expect(button("Cut off…")).toBeUndefined();
  for (const show of ["silent", "problem", "ended", "off"]) {
    await draw(show);
    expect(button("Cut off…"), show).toBeTruthy();
  }
});

it("a cut-off leaves the accounts that people made here that way, and leads to them", async () => {
  await draw("on");
  const list = { to: "/team", search: { section: "users", show: "unchecked" } };
  expect(button("1 account to check")).toBeUndefined(); // while it signs people in it is in the menu
  await click(button("Cut off…"));
  expect(text()).toContain("Accounts, rights and passwords stay, also 1 account that somebody made here that way and whose address nobody checked.");
  await click(button("Cut off"));
  await click(button("1 account to check"));
  expect(router.navigate).toHaveBeenLastCalledWith(list);
});

it("what is left of a main instance can be cut off also while this one signs people in itself", async () => {
  await draw("ended");
  const left = { ...(await api.main()), sessions: 0, made: 1, accounts: 0 };
  const issuer = { ...(await api.issuer()), enabled: true };
  await draw("ended", { main: async () => left, issuer: async () => issuer });
  expect(text()).toContain("Sign-in for the others");
  expect(button("Cut off…")).toBeTruthy();
  await draw("ended", { main: async () => ({ ...left, made: 0 }), issuer: async () => issuer });
  expect(button("Cut off…")).toBeUndefined();
});

it("one that ended or was cut off comes back only with a new setup code", async () => {
  for (const show of ["cut", "ended"]) {
    await draw(show);
    const on = vi.spyOn(api, "on");
    enterCode.mockClear();
    await click(theSwitch());
    expect(enterCode, show).toHaveBeenCalledTimes(1);
    expect(on).not.toHaveBeenCalled();
  }
  await draw("off");
  const on = vi.spyOn(api, "on");
  await click(theSwitch());
  expect(on).toHaveBeenCalledTimes(1); // switched off here: no code needed
});

it("shows what uses the sign-in of this one, and offers both sides while neither is set up", async () => {
  await draw("issue");
  for (const word of ["Sign-in for the others", "Everybody · 4 signed in", "2 people · 1 signed in", "Setup code waits there", "It stopped using this sign-in", "Ken Thompson left here"]) expect(text()).toContain(word);
  await draw("");
  expect(text()).toContain("People sign in here with accounts of this instance");
  expect(button("Use a main instance")).toBeTruthy();
  expect(theSwitch().getAttribute("aria-checked")).toBe("false");
});

it("signing out everywhere else asks first", async () => {
  await draw("on");
  const out = vi.spyOn(api, "elsewhere");
  await act(async () => void signOutElsewhere());
  await settle();
  expect(text()).toContain("Sign out everywhere else?");
  expect(out).not.toHaveBeenCalled();
  await click(button("Sign out there"));
  expect(out).toHaveBeenCalledTimes(1);
});
