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
