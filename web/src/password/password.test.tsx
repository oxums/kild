// The dialog that changes a password, the page behind a link, and "Forgot your
// password?" (D435).
import { QueryClientProvider } from "@tanstack/react-query";
import { MotionGlobalConfig } from "motion/react";
import { act, type ReactNode } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { ApiError, setApi, type KildApi } from "@/api/api";
import { createHttpApi } from "@/api/http";
import { qk } from "@/api/queries";
import type { Session } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { SignInScreen } from "@/screens/SignIn";
import { setTeamApi, type TeamApi, type TeamUser } from "@/team/api";
import { ChangePasswordHost } from "./ChangeDialog";
import { PasswordLinkDialog } from "./LinkDialog";
import { dialog, passwordTitle, rememberReset, RESET_COMMAND, STAYS, takeReset } from "./logic";
import { ResetPage } from "./ResetPage";

vi.mock("@tanstack/react-router", async (real) => ({ ...(await real<object>()), useNavigate: () => vi.fn() }));
(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
MotionGlobalConfig.skipAnimations = true;

let el: HTMLDivElement;
let root: Root;
let session: Partial<Session>;
let sso: { providers: { id: string; kind: string; name: string }[]; ssoOnly: boolean; passwordMail?: boolean };
const ask = vi.fn<() => Promise<Partial<Session> | null>>();
const changePassword = vi.fn<TeamApi["changePassword"]>();
const createPasswordLink = vi.fn<TeamApi["createPasswordLink"]>();
const inspectPasswordLink = vi.fn<TeamApi["inspectPasswordLink"]>();
const usePasswordLink = vi.fn<TeamApi["usePasswordLink"]>();
const requestPasswordLink = vi.fn<TeamApi["requestPasswordLink"]>();

const text = () => document.body.textContent ?? "";
const settle = async () => {
  for (let i = 0; i < 8; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
};
const draw = async (page: ReactNode) => {
  await act(async () => root.render(<QueryClientProvider client={queryClient}>{page}</QueryClientProvider>));
  await settle();
};
const field = (id: string) => document.getElementById(id) as HTMLInputElement | null;
const button = (label: string) => [...document.querySelectorAll<HTMLElement>("button, a")].find((b) => b.textContent?.trim() === label)!;
const click = async (b: HTMLElement) => {
  await act(async () => b.click());
  await settle();
};
const type = async (id: string, v: string) =>
  act(async () => {
    Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!.call(field(id), v);
    field(id)!.dispatchEvent(new Event("input", { bubbles: true }));
  });
const openDialog = async (s: Partial<Session> = {}) => {
  session = { ...session, ...s };
  queryClient.setQueryData(qk.session, session); // nobody sees the shell before it is known
  await draw(<ChangePasswordHost />);
  await act(async () => dialog.open());
  await settle();
};
const refuse = (status: number, code: string, detail = "Why.") => () => Promise.reject(new ApiError(status, "Title", detail, code));

beforeEach(() => {
  vi.stubGlobal("ResizeObserver", class { observe() {} unobserve() {} disconnect() {} });
  queryClient.clear();
  sessionStorage.clear();
  session = { user: { id: "u1", name: "Ada", email: "ada@example.com", role: "user" } as Session["user"], hasPassword: true };
  sso = { providers: [{ id: "okta", kind: "oidc", name: "Okta" }, { id: "gh", kind: "github", name: "GitHub" }], ssoOnly: false, passwordMail: true };
  changePassword.mockReset().mockResolvedValue({ ended: 2 });
  createPasswordLink.mockReset().mockImplementation(async (_id, send) => ({ expiresAt: "2027-01-01T10:00:00Z", url: send ? undefined : "https://kild.example/reset#token=kild_pwd_x" }));
  inspectPasswordLink.mockReset().mockResolvedValue({ email: "ada@example.com", name: "Ada", madeBy: "Grace", expiresAt: "2027-01-01T10:00:00Z", hasPassword: true });
  usePasswordLink.mockReset().mockResolvedValue({ email: "ada@example.com", ended: 2 });
  requestPasswordLink.mockReset().mockResolvedValue();
  ask.mockReset().mockImplementation(async () => session);
  setApi({ session: ask, setupStatus: async () => ({ setupComplete: true }), settings: async () => ({ defs: [], values: [] }) } as unknown as KildApi);
  setTeamApi({ changePassword, createPasswordLink, inspectPasswordLink, usePasswordLink, requestPasswordLink, ssoOptions: async () => sso, identities: async () => [{ providerId: "okta", email: "ada@example.com" }] } as unknown as TeamApi);
  el = document.body.appendChild(document.createElement("div"));
  root = createRoot(el);
});
afterEach(() => {
  act(() => {
    dialog.close();
    root.unmount();
  });
  el.remove();
  setTeamApi(null);
  history.replaceState(null, "", "/");
  vi.unstubAllGlobals();
});

it("says what stays, signs the other browsers out, and renews what is known of the session", async () => {
  await openDialog();
  expect(text()).toContain("Change your password");
  expect(text()).toContain(STAYS);
  expect(passwordTitle()).toBe("Change your password…");
  await type("password-current", "the old one");
  await type("password-new", "a new long one");
  await click(button("Change it"));
  expect(changePassword).toHaveBeenCalledWith({ current: "the old one", password: "a new long one", keepSessions: false });
  expect(dialog.get()).toBe(0);
  expect(ask).toHaveBeenCalled(); // the browser has another session now
});

it("Enter presses the button, which waits for the answer before it can be pressed again", async () => {
  await openDialog();
  const send = button("Change it") as HTMLButtonElement;
  expect(send.type).toBe("submit");
  expect(send.form).toBe(field("password-new")!.form);
  await click(send);
  expect(text()).toContain("Enter the password you have now.");
  expect(document.activeElement?.id).toBe("password-current");
  let answer: (v: { ended: number }) => void = () => {};
  changePassword.mockImplementation(() => new Promise((r) => (answer = r)));
  await type("password-current", "the old one");
  await type("password-new", "a new long one");
  await click(send);
  await click(send);
  expect(changePassword).toHaveBeenCalledTimes(1);
  await act(async () => answer({ ended: 0 }));
  expect(dialog.get()).toBe(0);
});

it("what the server says about the session's password arrives", async () => {
  const s = { user: { id: "u1" }, setupComplete: true, hasPassword: false, firstPasswordUntil: "2027-01-01T10:00:00Z", passwordOff: true, throughMain: true, mustConfirm: true };
  vi.stubGlobal("fetch", async () => new Response(JSON.stringify(s), { headers: { "Content-Type": "application/json" } }));
  expect(await createHttpApi("https://kild.example").session()).toEqual(s);
});

it("the other browsers can stay", async () => {
  await openDialog();
  await click(document.querySelector<HTMLElement>('[aria-label="Sign my other browsers out"]')!);
  await type("password-current", "the old one");
  await type("password-new", "a new long one");
  await click(button("Change it"));
  expect(changePassword).toHaveBeenCalledWith(expect.objectContaining({ keepSessions: true }));
});

it("puts what is wrong at the field it is about, with the cursor in it", async () => {
  await openDialog();
  await type("password-current", "not mine");
  await type("password-new", "short");
  await click(button("Change it"));
  expect(changePassword).not.toHaveBeenCalled();
  expect(document.activeElement?.id).toBe("password-new");

  await type("password-new", "a new long one");
  changePassword.mockImplementation(refuse(403, "wrong_password"));
  await click(button("Change it"));
  expect(field("password-current")!.getAttribute("aria-invalid")).toBe("true");
  expect(field("password-new")!.getAttribute("aria-invalid")).toBeNull();
  expect(document.activeElement?.id).toBe("password-current");
  expect(text()).toContain("That is not the password you have now.");

  changePassword.mockImplementation(refuse(422, "weak_password", "It is one of the most used passwords."));
  await click(button("Change it"));
  expect(field("password-new")!.getAttribute("aria-invalid")).toBe("true");
  expect(document.activeElement?.id).toBe("password-new");
  expect(text()).toContain("It is one of the most used passwords.");
  expect(field("password-new")!.value).toBe("a new long one"); // to be corrected, not typed again
});

it("a first password takes no old one, only a fresh sign-in", async () => {
  await openDialog({ hasPassword: false, firstPasswordUntil: new Date(Date.now() + 600_000).toISOString() });
  expect(text()).toContain("Set a password");
  expect(passwordTitle()).toBe("Set a password…");
  expect(field("password-current")).toBeNull();
  await type("password-new", "a new long one");
  changePassword.mockImplementationOnce(refuse(403, "sign_in_again")); // the time ran out meanwhile
  await click(button("Set the password"));
  expect(text()).toContain("Sign in once more first");
});

it("long after the sign-in, a first password starts with another one, at a provider they connected", async () => {
  await openDialog({ hasPassword: false });
  expect(text()).toContain("Sign in once more first");
  expect(field("password-new")).toBeNull();
  expect(button("Sign in with Okta").getAttribute("href")).toBe("/v1/sso/okta/start?redirect=%2Fteam%3Fsection%3Daccount%26password%3Dtrue");
  expect(button("Sign in with GitHub")).toBeUndefined(); // it would make them somebody else
});

it("where only single sign-on counts there is nothing to change", async () => {
  await openDialog({ passwordOff: true });
  expect(text()).toContain("Passwords are off");
  expect(field("password-new")).toBeNull();
});

it("a link sets the password of the person it names, and then leads to the sign-in page", async () => {
  const replace = vi.fn();
  vi.stubGlobal("location", { hash: "#token=kild_pwd_abc", search: "", href: "https://kild.example/reset", origin: "https://kild.example", replace });
  await draw(<ResetPage />);
  expect(inspectPasswordLink).toHaveBeenCalledWith("kild_pwd_abc");
  expect(text()).toContain("ada@example.com");
  expect(text()).toContain("Grace");
  expect(text()).toContain("It signs you out in every browser.");
  expect(document.activeElement?.id).toBe("reset-password");
  await type("reset-password", "a new long one");
  usePasswordLink.mockImplementationOnce(refuse(422, "weak_password"));
  ask.mockResolvedValue(null); // it ended with the others
  await click(button("Set the password"));
  expect(replace).not.toHaveBeenCalled();
  await click(button("Set the password"));
  expect(usePasswordLink).toHaveBeenLastCalledWith("kild_pwd_abc", "a new long one");
  expect(replace).toHaveBeenCalledWith("/signin");
  expect(takeReset()).toBe("ada@example.com");
  expect(takeReset()).toBe(""); // once
});

it("whoever is signed in as somebody else here stays so, and is told", async () => {
  const replace = vi.fn();
  vi.stubGlobal("location", { hash: "#token=kild_pwd_abc", search: "", href: "https://kild.example/reset", origin: "https://kild.example", replace });
  ask.mockResolvedValue({ user: { email: "grace@example.com" } as Session["user"] });
  await draw(<ResetPage />);
  await type("reset-password", "a new long one");
  await click(button("Set the password"));
  expect(text()).toContain("ada@example.com signs in with it from now on. This browser is still signed in as grace@example.com.");
  expect(replace).not.toHaveBeenCalled();
  expect(takeReset()).toBe("");
});

it("a link that is over, or was cut short, says what to do", async () => {
  vi.stubGlobal("location", { hash: "#token=", search: "", href: "https://kild.example/reset", origin: "https://kild.example" });
  await draw(<ResetPage />);
  expect(text()).toContain("This link is incomplete");
  expect(inspectPasswordLink).not.toHaveBeenCalled();
  act(() => root.unmount());
  root = createRoot(el);
  vi.stubGlobal("location", { hash: "#token=kild_pwd_old", search: "", href: "https://kild.example/reset", origin: "https://kild.example" });
  inspectPasswordLink.mockImplementation(refuse(404, "password_link_gone", "It was used, it ran out."));
  await draw(<ResetPage />);
  expect(text()).toContain("It was used, it ran out.");
  expect(field("reset-password")).toBeNull();
});

it("forgotten: every address gets the same answer, and the address typed at the form is taken over", async () => {
  await draw(<SignInScreen />);
  await type("signin-email", "nobody@example.com");
  await click(button("Forgot your password?"));
  expect(field("forgot-email")!.value).toBe("nobody@example.com");
  expect(document.activeElement?.id).toBe("forgot-email");
  expect(text()).toContain(RESET_COMMAND);
  await click(button("Send the link"));
  expect(requestPasswordLink).toHaveBeenCalledWith("nobody@example.com");
  expect(text()).toContain("If nobody@example.com has an account here, a link to set a new password is on its way.");
  expect(document.activeElement?.textContent).toBe("Look into your mail"); // the button is gone, the place is kept
  await click(button("Back to sign in"));
  expect(field("signin-email")!.value).toBe("nobody@example.com");
});

it("forgotten, and this Kild sends no mail: an admin makes the link", async () => {
  sso.passwordMail = false;
  await draw(<SignInScreen />);
  await click(button("Forgot your password?"));
  expect(field("forgot-email")).toBeNull();
  expect(text()).toContain("Ask an admin for a link to set a new one: Team → Users → Reset password.");
  expect(document.activeElement?.textContent).toBe("Forgot your password?");
});

it("forgotten, and only single sign-on counts: nobody is sent to an admin for a link that nobody can make", async () => {
  sso.ssoOnly = true;
  await draw(<SignInScreen />);
  await click(button("Forgot your password?"));
  expect(text()).toContain("This Kild only allows single sign-on");
  expect(text()).not.toContain("Ask an admin");
  expect(text()).toContain(RESET_COMMAND); // the owner's way in stays
});

it("forgotten, and nothing is known of the mail yet: the form stays where it is", async () => {
  delete sso.passwordMail;
  await draw(<SignInScreen />);
  await click(button("Forgot your password?"));
  expect(document.activeElement?.id).toBe("forgot-email");
});

it("back at the sign-in page the address is there and the cursor is in the password", async () => {
  rememberReset("ada@example.com");
  await draw(<SignInScreen />);
  expect(text()).toContain("Your new password is set.");
  expect(field("signin-email")!.value).toBe("ada@example.com");
  expect(document.activeElement?.id).toBe("signin-password");
});

it("an admin gets the link to pass on once, and never a field for the password", async () => {
  const bo = { id: "bo", name: "Bo", email: "bo@example.com", role: "user", hasPassword: true } as TeamUser;
  const onClose = vi.fn();
  await draw(<PasswordLinkDialog user={bo} onClose={onClose} />);
  expect(text()).toContain("A new password for Bo");
  expect(document.querySelector("input")).toBeNull();
  await click(button("Show the link"));
  expect(createPasswordLink).toHaveBeenCalledWith("bo", false);
  expect(text()).toContain("https://kild.example/reset#token=kild_pwd_x");
  expect(text()).toContain("it is not shown again");
  await draw(<PasswordLinkDialog user={undefined} onClose={onClose} />);
  await draw(<PasswordLinkDialog user={bo} onClose={onClose} />);
  expect(text()).not.toContain("kild_pwd_x"); // opened again, it asks again

  await click(button("Mail it to them"));
  expect(createPasswordLink).toHaveBeenLastCalledWith("bo", true);
  expect(onClose).toHaveBeenCalled();

  await draw(<PasswordLinkDialog user={undefined} onClose={onClose} />);
  await draw(<PasswordLinkDialog user={{ ...bo, id: "grace", role: "admin" }} onClose={onClose} />);
  expect(button("Mail it to them")).toBeUndefined();
});
