// What the pages about passwords share (D435), without React.
import { queryClient } from "@/app/queryClient";
import { ApiError } from "@/api/api";
import { qk } from "@/api/queries";
import type { Session } from "@/api/types";
import { problemOf } from "@/screens/fields";

/** What a new password leaves alone. Said before it is set, wherever that happens. */
export const STAYS = "Access tokens, SSH keys, terminal links and connected accounts keep working.";
/** On the server's own machine, also when nobody can sign in or Kild does not run. */
export const RESET_COMMAND = "sudo kild password reset";

export const browsersOut = (n: number) => (n ? `${n} other ${n === 1 ? "browser was" : "browsers were"} signed out.` : undefined);

export const pause = (e: ApiError) => ((e.retryAfter ?? 60) < 90 ? `${e.retryAfter ?? 60} seconds` : `${Math.ceil(e.retryAfter! / 60)} minutes`);

/** Where an error belongs: at the field with the password they have, or at the new one. */
export function refused(e: unknown): { at: "current" | "next"; text: string } {
  if (e instanceof ApiError) {
    if (e.code === "wrong_password") return { at: "current", text: "That is not the password you have now." };
    if (e.status === 429) return { at: "current", text: `Too many tries. Try again in ${pause(e)}.` };
  }
  const p = problemOf(e);
  return { at: "next", text: [p.title, p.detail].filter(Boolean).join(": ") };
}

const DONE = "kild.password.reset";
/** Hands whose password was just set to the sign-in page, which fills the address in. Not in the address bar: that ends up in history and logs. */
export function rememberReset(email: string) {
  try {
    sessionStorage.setItem(DONE, email);
  } catch {
    // private mode: they type their address
  }
}
export function takeReset(): string {
  try {
    const email = sessionStorage.getItem(DONE) ?? "";
    sessionStorage.removeItem(DONE);
    return email;
  } catch {
    return "";
  }
}

// ---- the dialog, openable from anywhere (account page, palette, list of people) ----

let asked = 0; // which time it is open, 0: closed
let seq = 0;
const listeners = new Set<() => void>();
const set = (n: number) => {
  asked = n;
  listeners.forEach((f) => f());
};
export const dialog = {
  open: () => set(++seq),
  close: () => set(0),
  get: () => asked,
  subscribe: (f: () => void) => {
    listeners.add(f);
    return () => listeners.delete(f);
  },
};

/** What the entry that opens it says. For menus and the palette, which read it when they open. */
export const passwordTitle = () => (queryClient.getQueryData<Session | null>(qk.session)?.hasPassword === false ? "Set a password…" : "Change your password…");
