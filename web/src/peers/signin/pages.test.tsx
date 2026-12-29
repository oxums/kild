// What people meet at the door: the button above the form, the page after
// coming back from the main instance, and the password dialog.
import { QueryClientProvider } from "@tanstack/react-query";
import { MotionGlobalConfig } from "motion/react";
import { act, type ReactNode } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { ApiError, setApi, type KildApi } from "@/api/api";
import { qk } from "@/api/queries";
import { queryClient } from "@/app/queryClient";
import { SignInScreen } from "@/screens/SignIn";
import { setTeamApi, type TeamApi } from "@/team/api";
import { tm } from "@/team/queries";
import { confirmHere, question } from "./again";
import { setSignInApi, type MainWelcome, type SignInApi } from "./api";
import { ConfirmHereHost } from "./ConfirmHere";
import { ConnectPage } from "./ConnectPage";

const go = vi.hoisted(() => vi.fn());
vi.mock("@tanstack/react-router", async (real) => ({ ...(await real<object>()), useNavigate: () => go }));
(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
MotionGlobalConfig.skipAnimations = true;

let el: HTMLDivElement;
let root: Root;
const text = () => document.body.textContent ?? "";
const settle = async () => {
  for (let i = 0; i < 8; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
};
const draw = async (page: ReactNode) => {
  await act(async () => root.render(<QueryClientProvider client={queryClient}>{page}</QueryClientProvider>));
  await settle();
};
const button = (label: string) => [...document.querySelectorAll<HTMLElement>("button, a")].find((b) => b.textContent?.trim() === label)!;
const click = async (b: HTMLElement) => {
  await act(async () => b.click());
  await settle();
};
const type = async (id: string, v: string) => {
  const i = document.getElementById(id) as HTMLInputElement;
  await act(async () => {
    Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!.call(i, v);
    i.dispatchEvent(new Event("input", { bubbles: true }));
  });
};
const welcome = (w: Partial<MainWelcome>): MainWelcome => ({ kind: "connect", main: "Frankfurt", name: "Ada", email: "ada@f.example", ready: false, password: true, providers: [], create: false, ask: ["Grace"], everyMs: 7 * 86_400_000, ...w });
const wrong = () => Promise.reject(new ApiError(403, "Wrong password", "Enter your current password to confirm.", "wrong_password"));

beforeEach(() => {
  vi.stubGlobal("ResizeObserver", class { observe() {} disconnect() {} });
  queryClient.clear();
  go.mockClear();
  setApi({ session: async () => null, settings: async () => ({ defs: [], values: [] }) } as unknown as KildApi);
  setTeamApi({ ssoOptions: async () => ({ main: "Frankfurt", providers: [], ssoOnly: false }) } as unknown as TeamApi);
  el = document.body.appendChild(document.createElement("div"));
  root = createRoot(el);
});
afterEach(() => {
  act(() => root.unmount());
  el.remove();
  setSignInApi(null);
  setTeamApi(null);
  history.replaceState(null, "", "/");
  vi.unstubAllGlobals();
});

it("TestMainOfflineLocalSignIn: the silent button says so in its place, and the form is ready to type in", async () => {
  history.replaceState(null, "", "/signin?next=/environments/env_1");
  let door = { name: "Frankfurt", open: true, detail: "" };
  setSignInApi({ door: async () => door } as unknown as SignInApi);
  queryClient.setQueryData(tm.ssoOptions, { main: "Frankfurt", providers: [], ssoOnly: false });
  await draw(<SignInScreen />);
  const open = button("Continue with FrankfurtWith the account you have there") as HTMLAnchorElement;
  expect(open.getAttribute("href")).toBe("/v1/peers/signin/start?to=%2Fenvironments%2Fenv_1");
  expect(document.activeElement?.id).toBe("signin-email");
  const size = [...open.classList].filter((c) => /^(h|w)-/.test(c));

  door = { name: "Frankfurt", open: false, detail: "Frankfurt does not answer. Sign in with your password for this instance." };
  await act(async () => void queryClient.invalidateQueries());
  await settle();
  const shut = button("Frankfurt does not answerUse the password you have here");
  expect([...shut.classList].filter((c) => /^(h|w)-/.test(c))).toEqual(size); // nothing moves
  expect(shut.tagName).toBe("BUTTON"); // it leads nowhere, and asks again
  expect(document.activeElement?.id).toBe("signin-email");
  expect(document.getElementById("signin-password")).toBeTruthy();
  door = { name: "Frankfurt", open: true, detail: "" };
  await click(shut);
  expect(text()).toContain("Continue with Frankfurt");
});

it("a name that comes after the form goes below it, so the field somebody types in stays where it is", async () => {
  let tell: (v: unknown) => void = () => {};
  setTeamApi({ ssoOptions: () => new Promise((r) => (tell = r)) } as unknown as TeamApi);
  setSignInApi({ door: async () => ({ name: "Frankfurt", open: true }) } as unknown as SignInApi);
  await draw(<SignInScreen />);
  const field = document.getElementById("signin-email")!;
  expect(document.activeElement).toBe(field);
  expect(text()).not.toContain("Continue with");
  await act(async () => tell({ main: "Frankfurt", providers: [], ssoOnly: false }));
  await settle();
  const late = button("Continue with FrankfurtWith the account you have there");
  expect(field.compareDocumentPosition(late) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  expect(document.activeElement).toBe(field);
});

it("TestConnectNeedsLocalSession: the first time takes the account here and its password", async () => {
  const confirm = vi.fn<SignInApi["confirm"]>(wrong);
  setSignInApi({ welcome: async () => welcome({}), confirm } as unknown as SignInApi);
  await draw(<ConnectPage />);
  expect(text()).toContain("Frankfurt says you are Ada (ada@f.example).");
  expect(text()).toContain("No account here? Ask Grace for an invite."); // nobody gets one by arriving
  expect((document.getElementById("connect-email") as HTMLInputElement).value).toBe(""); // what is said over there is not filled in
  await click(button("Connect"));
  expect(confirm).not.toHaveBeenCalled();
  await type("connect-email", " ada@here.example ");
  await type("connect-password", "secret");
  await click(button("Connect"));
  expect(confirm).toHaveBeenCalledWith({ email: "ada@here.example", password: "secret" });
  expect(text()).toContain("Wrong password");
  expect(go).not.toHaveBeenCalled();
  confirm.mockResolvedValue({ session: {} as never, redirect: "/environments/env_1", until: "" });
  await click(button("Connect"));
  expect(go).toHaveBeenCalledWith({ href: "/environments/env_1", replace: true });
});

it("an admin confirms with the password alone, and an arrival that is over leads back to the form", async () => {
  setSignInApi({ welcome: async () => welcome({ kind: "confirm" }) } as unknown as SignInApi);
  await draw(<ConnectPage />);
  expect(text()).toContain("You are an admin here, so Frankfurt alone does not let you in. This browser is not asked again for 1 week.");
  expect(document.getElementById("connect-email")).toBeNull();
  expect(document.activeElement?.id).toBe("connect-password");
  act(() => root.unmount());
  root = createRoot(el);
  queryClient.clear();
  setSignInApi({ welcome: () => Promise.reject(new ApiError(410, "Start again from the sign-in page", "You were away too long.", "arrival_gone")) } as unknown as SignInApi);
  await draw(<ConnectPage />);
  expect(text()).toContain("Start again from the sign-in page");
  expect(button("Go to the sign-in page").getAttribute("href")).toBe("/signin");
});

it("the password dialog goes on only with the right one, and says so to whoever waits", async () => {
  const confirm = vi.fn<SignInApi["confirm"]>(wrong);
  setSignInApi({ welcome: async () => welcome({ kind: "again" }), confirm } as unknown as SignInApi);
  queryClient.setQueryData(qk.session, { user: { id: "usr_1", email: "ada@here.example" }, throughMain: true, mustConfirm: true } as never);
  await draw(<ConfirmHereHost />);
  expect(document.querySelector("[role=dialog]")).toBeNull();
  let went: boolean | undefined;
  await act(async () => void confirmHere().then((ok) => (went = ok)));
  await settle();
  expect(text()).toContain("Enter your password for this instance");
  await type("confirm-here-password", "nope");
  await click(button("Go on"));
  expect(text()).toContain("That is not your password for this instance.");
  expect(went).toBeUndefined();
  expect(document.activeElement?.id).toBe("confirm-here-password"); // to be typed over
  expect((button("Go on") as HTMLButtonElement).form).toBe((document.activeElement as HTMLInputElement).form); // Enter presses it
  confirm.mockResolvedValue({ session: {} as never, until: "" });
  await click(button("Go on"));
  expect(confirm).toHaveBeenLastCalledWith({ again: true, password: "nope" });
  expect(went).toBe(true);
  expect(question.get()).toBe(0);
});
