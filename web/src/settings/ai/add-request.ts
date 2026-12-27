// "Add provider" from elsewhere (the assistant's no-provider error): the AI
// providers card opens its add dialog, whether it mounts now or already shows.
let pending = false;
const EVENT = "kild:add-ai-provider";

export function requestAddProvider() {
  pending = true;
  window.dispatchEvent(new Event(EVENT));
}

/** True once per request: the card's initial state, then its event listener. */
export function takeAddRequest(): boolean {
  const p = pending;
  pending = false;
  return p;
}

export function onAddRequest(f: () => void): () => void {
  const h = () => takeAddRequest() && f();
  window.addEventListener(EVENT, h);
  return () => window.removeEventListener(EVENT, h);
}

/** Settings, AI from anywhere; with add, its "Add provider" dialog. */
export function openAiSettings(add: boolean) {
  if (add) requestAddProvider();
  // loaded when asked for: the router imports every page
  void import("@/app/router").then(({ router }) => router.navigate({ to: "/settings", search: { section: "AI" } }));
}
