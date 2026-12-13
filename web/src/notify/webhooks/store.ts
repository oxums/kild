// Screen state that actions started from anywhere (palette, menus, buttons)
// need to reach: the secret being shown, the editor and pause dialogs, and the
// inline results of Send test and Redeliver. Outside React, like ../parts.ts.
import { useSyncExternalStore } from "react";
import type { Draft } from "./logic";
import type { Webhook, WebhookDelivery } from "./types";

export interface SecretShown {
  webhookId: string;
  title: string;
  secret: string;
  previous?: string;
  previousExpires?: string;
  /** Why it is shown: "created" warns it is shown once; "rotated" explains the overlap. */
  why: "created" | "rotated" | "revealed";
}

export interface InlineResult {
  /** The delivery the server answered with (its last attempt is the result). */
  delivery?: WebhookDelivery;
  /** The request itself failed (what/why/fix). */
  error?: string;
  at: number;
}

interface State {
  secret: SecretShown | null;
  /** The webhook being edited; "new" for the create sheet. */
  editing: Webhook | "new" | null;
  /** Starting values for "new" (the Slack / Discord quick starts). */
  preset: Partial<Draft> | null;
  pausing: Webhook | null;
  /** Send test results by webhook id. */
  tests: Record<string, InlineResult>;
  /** Redeliver results by delivery id. */
  redeliveries: Record<string, InlineResult>;
}

let state: State = { secret: null, editing: null, preset: null, pausing: null, tests: {}, redeliveries: {} };
const subs = new Set<() => void>();

export function setHookUi(patch: Partial<State> | ((s: State) => Partial<State>)) {
  state = { ...state, ...(typeof patch === "function" ? patch(state) : patch) };
  subs.forEach((f) => f());
}

export const getHookUi = () => state;

export function useHookUi<T>(pick: (s: State) => T): T {
  return useSyncExternalStore(
    (f) => {
      subs.add(f);
      return () => subs.delete(f);
    },
    () => pick(state),
  );
}

export const openEditor = (w: Webhook | "new", preset: Partial<Draft> | null = null) => setHookUi({ editing: w, preset });
export const showSecret = (s: SecretShown) => setHookUi({ secret: s });
