// "Add provider" from elsewhere (the assistant's no-provider error, a service
// that runs a model): the AI providers card opens its add dialog, whether it
// mounts now or already shows.
import type { Icon } from "@/api/types";

export interface AddRequest {
  /** Filled in already: a service of Kild that runs a model (from-service.ts). */
  prefill?: Prefill;
}

export interface Prefill {
  component: string;
  service: string;
  icon?: Icon;
  url: string;
  config: Record<string, unknown>;
}

let pending: AddRequest | null = null;
const EVENT = "kild:add-ai-provider";

export function requestAddProvider(prefill?: Prefill) {
  pending = { prefill };
  window.dispatchEvent(new Event(EVENT));
}

/** Once per request: the card's initial state, then its event listener. */
export function takeAddRequest(): AddRequest | null {
  const p = pending;
  pending = null;
  return p;
}

export function onAddRequest(f: (r: AddRequest) => void): () => void {
  const h = () => {
    const r = takeAddRequest();
    if (r) f(r);
  };
  window.addEventListener(EVENT, h);
  return () => window.removeEventListener(EVENT, h);
}

/** Settings, AI from anywhere; with add, its "Add provider" dialog. */
export function openAiSettings(add: boolean | Prefill) {
  if (add) requestAddProvider(add === true ? undefined : add);
  // loaded when asked for: the router imports every page
  void import("@/app/router").then(({ router }) => router.navigate({ to: "/settings", search: { section: "AI" } }));
}
