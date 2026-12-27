// A service that was never deployed has no status, and none of the strips may count on one: the
// React Compiler takes a `status!.x` in a click handler as proof that there is one.
import { act } from "react";
import { createRoot } from "react-dom/client";
import { expect, it } from "vitest";
import type { Resource } from "@/api/types";
import { PauseBanner, SilentBanner, SleepBanner } from "./SleepBanner";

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
