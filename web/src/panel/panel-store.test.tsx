// @vitest-environment jsdom
import { act } from "react";
import { createRoot } from "react-dom/client";
import { afterEach, expect, it, vi } from "vitest";
import { canvasHandle, type CanvasApi } from "@/canvas/handle";
import { openDeployment, useSheetHost } from "./panel-store";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
afterEach(() => canvasHandle.set(null));

function Host() {
  useSheetHost();
  return null;
}

it("opens the service first when no panel can show the deployment page", () => {
  const openResource = vi.fn();
  canvasHandle.set({ openResource } as unknown as CanvasApi);
  openDeployment("svc", "dep", "security");
  expect(openResource).toHaveBeenCalledExactlyOnceWith("svc", "deployments");

  const root = createRoot(document.createElement("div"));
  act(() => root.render(<Host />));
  openDeployment("svc", "dep", "security");
  expect(openResource).toHaveBeenCalledTimes(1);

  act(() => root.unmount());
  openDeployment("svc", "dep");
  expect(openResource).toHaveBeenCalledTimes(2);
});
