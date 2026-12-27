// What a guest's tab holds: the link's token, and the session it was turned
// into. The token comes after the # of the address, which browsers send to
// nobody, and is taken out of the address at once: it is not left in the
// history, a bookmark or a screenshot. sessionStorage keeps it for this tab
// alone, so a reload and the way back from single sign-on find it again.
import type { TerminalJoined } from "./api";
import { tokenOf } from "./logic";

export interface Held {
  token: string;
  /** Asking again with the same key after a lost answer gives the same session and spends nothing. */
  attempt: string;
  /** The click happened and the answer is not here yet: a reload asks again instead of asking for the click. */
  joining?: boolean;
  session?: TerminalJoined;
}

const KEY = "kild.join";
let memory: Held | null = null; // where storage is blocked

export function readHeld(): Held | null {
  try {
    const v = JSON.parse(sessionStorage.getItem(KEY) ?? "null") as Held | null;
    return v?.token ? v : memory;
  } catch {
    return memory;
  }
}

export function hold(h: Held | null): Held | null {
  memory = h;
  try {
    if (h) sessionStorage.setItem(KEY, JSON.stringify(h));
    else sessionStorage.removeItem(KEY);
  } catch {
    // blocked: a reload asks for the link again
  }
  return h;
}

const attemptKey = () => crypto.getRandomValues(new Uint32Array(6)).reduce((s, n) => s + n.toString(36).padStart(7, "0"), "");

export const freshHeld = (token: string): Held => ({ token, attempt: attemptKey() });

/** Takes the token out of the address. "bad": there is something after the #, but it is no token. */
export function takeLink(): Held | "bad" | null {
  const hash = location.hash;
  if (hash.length < 2) return readHeld();
  history.replaceState(history.state, "", location.pathname + location.search);
  const token = tokenOf(hash);
  if (!token) return "bad";
  const held = readHeld();
  return held?.token === token ? held : hold(freshHeld(token));
}
