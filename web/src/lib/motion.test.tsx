// useSpring and useReduce follow ui.motion.* while mounted. The React Compiler
// memoized their plain getSetting reads by the preset name, so a change to
// speed or "Reduce motion" applied only after a reload.
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it } from "vitest";
import { putResolved } from "@/settings/store";
import { useReduce, useSpring } from "./motion";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

function Probe() {
  const t = useSpring("snappy");
  const reduce = useReduce();
  return <output data-reduce={String(reduce)} data-type={t.type} data-duration={String(t.duration)} />;
}

let el: HTMLDivElement;
let root: Root;
beforeEach(() => {
  el = document.createElement("div");
  document.body.append(el);
  root = createRoot(el);
});
afterEach(() => {
  act(() => root.unmount());
  el.remove();
});

const out = () => el.querySelector("output")!.dataset;

describe("motion settings", () => {
  it("switches to fades when Reduce motion is turned on, and scales with speed", () => {
    act(() => root.render(<Probe />));
    expect(out().reduce).toBe("false");
    expect(out().type).toBe("spring");

    act(() => putResolved({ key: "ui.motion.reduce", value: "always", source: "override" }));
    expect(out().reduce).toBe("true");
    expect(out().type).toBe("tween");

    act(() => putResolved({ key: "ui.motion.speed", value: 2, source: "override" }));
    expect(out().duration).toBe(String(0.15 / 2));
  });
});
