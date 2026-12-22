// The component index REST seam (core/api/ops_index.go, D362): browse what
// others publish, install it after reading what it asks for, update, pin.
// Instance admins only. Live: component.index on the "instance" topic carries
// an installation as it runs, or null when the list changed.
// ?mock=1 uses ./mock.ts, loaded on first use.
import * as sdk from "@/gen/api/sdk.gen";
import type {
  ComponentPermission,
  IndexDetail,
  IndexInstallBody,
  IndexItem,
  IndexList,
  IndexOperation,
  IndexRevocation,
  IndexSource,
  IndexVersionView,
} from "@/gen/api/types.gen";
import { backendOf, o } from "@/traces/http";
import { packagesApi } from "../api";

export type { ComponentPermission, IndexDetail, IndexInstallBody, IndexItem, IndexList, IndexOperation, IndexRevocation, IndexSource, IndexVersionView };

export interface IndexApi {
  /** The list as last read. Opens no connection. */
  list(): Promise<IndexList>;
  /** Downloads and verifies every index now. */
  refresh(): Promise<IndexList>;
  /** The readme and every version of one. index: which, when several offer the id. */
  get(id: string, index?: string): Promise<IndexDetail>;
  /** Starts it and answers at once; the rest arrives as component.index events. */
  install(id: string, body: IndexInstallBody): Promise<IndexOperation>;
  /** Only while it downloads. */
  cancel(id: string): Promise<void>;
  pin(id: string, pinned: boolean): Promise<void>;
  /** Removes its package file. Always what the person confirmed. */
  uninstall(file: string): Promise<void>;
}

const at = (id: string) => {
  const [kind = "", name = ""] = id.split("/");
  return { ...o, path: { kind, name } };
};

const live: IndexApi = {
  list: async () => (await sdk.listComponentIndex(o)).data,
  refresh: async () => (await sdk.refreshComponentIndex(o)).data,
  get: async (id, index) => (await sdk.getComponentIndexEntry({ ...at(id), query: { index } })).data,
  install: async (id, body) => (await sdk.installComponentIndexEntry({ ...at(id), body })).data,
  cancel: async (id) => void (await sdk.cancelComponentIndexInstall(at(id))),
  pin: async (id, pinned) => void (await sdk.pinComponentIndexEntry({ ...at(id), body: { pinned } })),
  uninstall: (file) => packagesApi.remove(file),
};

const b = backendOf<IndexApi>(live, () => import("./mock").then((m) => m.mockIndex()));
/** Use this, never `live` or the mock directly. */
export const indexApi = b.api;
/** Tests: replace the backend. */
export const setIndexApi = b.setOverride;
