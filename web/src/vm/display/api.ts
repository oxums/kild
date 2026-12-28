// The seam to a machine's screen (core/api/ops_vm_display.go, D396): opening it
// for one viewer, and the viewer itself, whose library is a file of its own
// that loads only here. Demo (?mock=1): mock/vm-display.ts.
import * as sdk from "@/gen/api/sdk.gen";
import { backendOf, o } from "@/traces/http";
import type { VmView } from "../api";
import type { ScreenViewer, ViewerOptions } from "./viewer";

export type ScreenOptions = Omit<ViewerOptions, "socket">;

export interface DisplayApi {
  /** The machine by its id alone: the page's address does not name the environment. */
  machine(id: string): Promise<VmView>;
  /** Connects to the screen for this viewer; answers the session. 409 display_in_use: somebody has it. */
  open(id: string, how: { takeOver?: boolean; resume?: string }): Promise<string>;
  viewer(id: string, session: string, options: ScreenOptions): Promise<ScreenViewer>;
}

const live: DisplayApi = {
  machine: async (id) => (await sdk.getVm({ ...o, path: { id } })).data,
  open: async (id, body) => (await sdk.openVmDisplay({ ...o, path: { id }, body })).data.session,
  viewer: async (id, session, options) => {
    const { Viewer } = await import("./viewer");
    const at = `${location.protocol === "https:" ? "wss" : "ws"}://${location.host}/v1/vms/${encodeURIComponent(id)}/display/${encodeURIComponent(session)}`;
    return new Viewer({ ...options, socket: () => new WebSocket(at) });
  },
};

const seam = backendOf<DisplayApi>(live, () => import("@/mock/vm-display").then((m) => m.mockDisplay));
export const displayApi = seam.api;
/** Tests: replace the backend. */
export const setDisplayApi = seam.setOverride;
