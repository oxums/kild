// A session that came through the main instance enters the password for this
// instance before it makes something that outlives it (D388,
// core/api/lasting.go). The server says so with 403 confirm_password, whatever
// was asked. This asks once, like GitHub's sudo mode, and sends the same
// request again, so no screen has to know about it.
import { qk } from "@/api/queries";
import type { Session } from "@/api/types";
import { queryClient } from "@/app/queryClient";

/** Everybody who waits for the open question; none: no question is open. */
let waiting: ((ok: boolean) => void)[] = [];
let asking = 0; // which question, 0: none
let seq = 0;
const listeners = new Set<() => void>();
const emit = () => listeners.forEach((f) => f());

/** Asks who they are, or joins the question that is open. True: this browser may go on. */
export function confirmHere(): Promise<boolean> {
  return new Promise((resolve) => {
    waiting.push(resolve);
    if (asking) return;
    asking = ++seq;
    emit();
  });
}
export function answer(ok: boolean) {
  const all = waiting;
  waiting = [];
  asking = 0;
  emit();
  all.forEach((f) => f(ok));
}
export const question = {
  subscribe: (f: () => void) => {
    listeners.add(f);
    return () => listeners.delete(f);
  },
  get: () => asking,
};

/** Only what this page sent to its own server. What another Kild answers must never open a question for a password. */
const here = (url: string) => new URL(url || location.href, location.href).origin === location.origin;

/** fetch, that asks and tries once more. Any other session goes straight through. */
export function confirming(send: typeof fetch): typeof fetch {
  return async (input, init) => {
    const req = input instanceof Request ? input : undefined;
    const method = (init?.method ?? req?.method ?? "GET").toUpperCase();
    const mine = !!queryClient.getQueryData<Session | null>(qk.session)?.throughMain && method !== "GET" && method !== "HEAD" && here(req?.url ?? String(input));
    if (!mine) return send(input, init);
    const again = req ? req.clone() : input; // a body can be read once
    const res = await send(input, init);
    if (res.status !== 403 || !here(res.url)) return res;
    const why = (await res.clone().json().catch(() => null)) as { code?: string } | null;
    if (why?.code !== "confirm_password") return res;
    return (await confirmHere()) ? send(again, init) : res;
  };
}

/** What the assistant may not do comes as text in an answer that went well (mcpProblemText in core/api), so the chat asks by itself. */
export function confirmRefused(result?: string) {
  if (result?.startsWith("Failed with HTTP 403 (confirm_password)")) void confirmHere();
}

/** The server would refuse for the same reason what this page does without a request of its own: leave, or open a window. */
export const mustConfirm = () => !!queryClient.getQueryData<Session | null>(qk.session)?.mustConfirm;
/** Before the browser leaves for such a page of the server. False: they thought better of it. */
export const mayLeave = async () => !mustConfirm() || confirmHere();

export function startConfirming() {
  window.fetch = confirming(window.fetch.bind(window));
}
