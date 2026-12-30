// A service that was never deployed has no status, and none of the strips may count on one: the
// React Compiler takes a `status!.x` in a click handler as proof that there is one.
import { act } from "react";
import { createRoot } from "react-dom/client";
import { expect, it, vi } from "vitest";
import type { Resource } from "@/api/types";
import { PauseBanner, SilentBanner, SleepBanner } from "./SleepBanner";

vi.mock("@/live/pull", () => ({ usePull: () => undefined }));
vi.stubGlobal("ResizeObserver", class { observe() {} disconnect() {} });

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

it("shows nothing for a service that was never deployed", () => {
  const r = { id: "res_new", name: "new" } as Resource;
  const el = document.createElement("div");
  const root = createRoot(el);
  act(() =>
    root.render(
      <>
        <SleepBanner envId="env_1" resource={r} />
        <PauseBanner envId="env_1" resource={r} />
        <SilentBanner resource={r} />
      </>,
    ),
  );
  expect(el.textContent).toBe("");
  act(() => root.unmount());
});

it.each([
  ["Sleeping: no traffic for 10m. The next request wakes it", "Sleeping. No traffic for 10m. The next request wakes it.Start"], // after "Sleeping": the reason, for screen readers
  ["Waking up: starting", "Waking up…"],
  ["Waking up: waiting for its health check", "Waking up…"],
  ["Waking up: waiting for a machine that can run it", "Waking up… Waiting for a machine that can run it."],
  ["Could not wake up: exited with code 1", "Couldn't wake up: exited with code 1. The next request tries again.LogsTry again"],
])("%s", (message, want) => {
  const r = { id: "res_1", name: "web", status: { state: "sleeping", deploymentId: "dep_1", message } } as Resource;
  const el = document.createElement("div");
  const root = createRoot(el);
  act(() => root.render(<SleepBanner envId="env_1" resource={r} />));
  expect(el.textContent).toBe(want);
  act(() => root.unmount());
});
