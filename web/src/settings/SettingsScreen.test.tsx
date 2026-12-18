// Coming back to Settings must not put an old value over one changed since:
// the settings list is never served from the query cache.
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act } from "react";
import { createRoot } from "react-dom/client";
import { expect, it } from "vitest";
import { setApi, type KildApi } from "@/api/api";
import { useServerSettings } from "./SettingsScreen";
import { getSetting, putResolved } from "./store";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

function Probe() {
  useServerSettings(undefined);
  return null;
}

const tick = () => act(async () => new Promise((r) => setTimeout(r, 10)));

it("leaving Settings and coming back keeps a value changed in between", async () => {
  let calls = 0;
  // The first load answers with the old value; the reload on the way back is still in flight.
  setApi({
    settings: () => (calls++ ? new Promise(() => {}) : Promise.resolve({ defs: [], values: [{ key: "ui.motion.speed", value: 1, source: "default" }] })),
  } as unknown as KildApi);
  const qc = new QueryClient();
  const el = document.createElement("div");
  const mount = async () => {
    const root = createRoot(el);
    await act(async () => root.render(<QueryClientProvider client={qc}><Probe /></QueryClientProvider>));
    await tick();
    return root;
  };

  const first = await mount();
  expect(getSetting("ui.motion.speed")).toBe(1);
  putResolved({ key: "ui.motion.speed", value: 2, source: "override", ref: { scope: "user" } }); // a write, or a live event
  act(() => first.unmount());
  await tick();

  const second = await mount();
  expect(calls).toBe(2); // asked the server again
  expect(getSetting("ui.motion.speed")).toBe(2); // and didn't load the old list meanwhile
  act(() => second.unmount());
});
