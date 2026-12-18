// useStringSetting / useNumberSetting fall back to a server-only def's default
// once the def arrives. The React Compiler memoized their plain settingDef()
// read by the key, so the fallback stayed empty until a reload.
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it } from "vitest";
import { mergeDefs } from "../store";
import type { SettingDef } from "../types";
import { useNumberSetting, useStringSetting } from "./hooks";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

function Probe() {
  return <output>{`${useStringSetting("ai.test.text")}|${useNumberSetting("ai.test.count", 7)}`}</output>;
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

describe("Settings › AI setting hooks", () => {
  it("use a def's default as soon as the def arrives", () => {
    act(() => root.render(<Probe />));
    expect(el.textContent).toBe("|7");
    act(() =>
      mergeDefs([
        { key: "ai.test.text", kind: "string", default: "openai", title: "Text", group: "AI" } as SettingDef,
        { key: "ai.test.count", kind: "int", default: 42, title: "Count", group: "AI" } as SettingDef,
      ]),
    );
    expect(el.textContent).toBe("openai|42");
  });
});
