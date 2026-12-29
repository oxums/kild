// Passwords in demo mode (?mock=1). One with "wrong" in it is not the one you have.
//
// &passwords=none: you have none yet and just signed in. late: none, and you signed in long ago. nomail: this
// Kild sends no mail. sso: only single sign-on. A link that ends in "gone" does not work any more.
import { ApiError } from "@/api/api";
import type { TeamApi, TeamUser } from "@/team/api";

const show = typeof location === "undefined" ? null : new URLSearchParams(location.search).get("passwords");
const inHours = (h: number) => new Date(Date.now() + h * 3_600_000).toISOString();
const wait = <T>(v: T) => new Promise<T>((r) => setTimeout(() => r(structuredClone(v)), 120 + Math.random() * 200));
const refuse = (status: number, title: string, detail: string, code: string) => wait(undefined).then(() => Promise.reject(new ApiError(status, title, detail, code)));
let has = show !== "none" && show !== "late";

export const passwordScene = {
  mails: show !== "nomail",
  ssoOnly: show === "sso",
  session: (role: string) => ({ hasPassword: has, firstPasswordUntil: !has && show === "none" ? inHours(0.2) : undefined, passwordOff: show === "sso" && role !== "owner" }),
};

const common = (password: string) =>
  /^(password|passw0rd|qwerty|12345|iloveyou)/i.test(password) &&
  refuse(422, "Choose another password", "It is one of the most used passwords, and those are tried first. Take a few words that have nothing to do with each other, or let a password manager make one.", "weak_password");

export function mockPasswords(users: TeamUser[]): Pick<TeamApi, "changePassword" | "createPasswordLink" | "revokePasswordLink" | "requestPasswordLink" | "inspectPasswordLink" | "usePasswordLink"> {
  const of = (id: string) => users.find((u) => u.id === id)!;
  return {
    changePassword: ({ current, password, keepSessions }) => {
      if (current !== undefined && (current.length < 4 || /wrong/i.test(current))) return refuse(403, "Wrong password", "Enter your current password to confirm.", "wrong_password");
      const no = common(password);
      if (no) return no;
      has = true;
      return wait({ ended: keepSessions ? 0 : 2 });
    },
    createPasswordLink: (id, send) => {
      const expiresAt = (of(id).passwordLinkUntil = inHours(24));
      return wait({ expiresAt, url: send ? undefined : `${location.origin}/reset#token=kild_pwd_${crypto.randomUUID().replaceAll("-", "")}` });
    },
    revokePasswordLink: (id) => {
      delete of(id).passwordLinkUntil;
      return wait(undefined);
    },
    requestPasswordLink: () => wait(undefined),
    inspectPasswordLink: (token) =>
      token.endsWith("gone")
        ? refuse(404, "This link does not work", "It was used, it ran out, it was withdrawn, or a newer one took its place. Ask for a new one, and check that you copied all of it.", "password_link_gone")
        : wait({ email: "ada@example.com", name: "Ada Lovelace", madeBy: token.endsWith("asked") ? undefined : "Grace Hopper", expiresAt: inHours(23), hasPassword: true }),
    usePasswordLink: (_token, password) => common(password) || wait({ email: "ada@example.com", ended: 2 }),
  };
}
