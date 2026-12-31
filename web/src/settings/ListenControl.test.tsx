// The control of cluster.listen: an address, or this server's Tailscale address alone.
import { act } from "react";
import { createRoot } from "react-dom/client";
import { expect, it, vi } from "vitest";
import { SettingControl } from "./screen-controls";
import type { SettingDef } from "./types";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

it("switches to the tailnet alone, and back to the address that was there", () => {
  const def = { key: "cluster.listen", kind: "string", title: "Node address", default: "", widget: "node-listen" } as unknown as SettingDef;
  const el = document.body.appendChild(document.createElement("div"));
  const root = createRoot(el);
  const onChange = vi.fn();
  const draw = (value: string) => act(() => root.render(<SettingControl def={def} value={value} onChange={onChange} id="x" />));
  const flip = () => act(() => el.querySelector<HTMLElement>('[role="switch"]')!.click());
  draw("10.0.0.1:7443");
  flip();
  expect(onChange).toHaveBeenLastCalledWith("tailscale");
  draw("tailscale");
  expect(el.querySelector("input:not([type=checkbox])")).toMatchObject({ disabled: true, value: "" });
  flip();
  expect(onChange).toHaveBeenLastCalledWith("10.0.0.1:7443");
  act(() => root.unmount());
  el.remove();
});
