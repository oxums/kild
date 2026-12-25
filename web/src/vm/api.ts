// The virtual machines REST seam (core/api/ops_vms.go, D368): the systems a
// machine can be made from, a machine as it is now, its power and its
// snapshots. Machines are added, changed and deleted through the changeset like
// every resource. Something of one changed: vm.updated on env.<id>.
// Mock (?mock=1): src/mock/vm.ts, loaded on first use.
import * as sdk from "@/gen/api/sdk.gen";
import type { VmCloudInit, VmImageView, VmSnapshotView, VmView } from "@/gen/api/types.gen";
import { arr, backendOf, o } from "@/traces/http";

export type { VmCloudInit, VmImageView, VmSnapshotView, VmView };
export type VmState = VmView["state"];

export interface VMApi {
  images(envId: string): Promise<VmImageView[]>;
  /** Every machine of an environment, in one request. */
  list(envId: string): Promise<VmView[]>;
  start(id: string): Promise<VmView>;
  /** force cuts the power. Without it a system that does not listen answers 409 vm_ignored_stop. */
  stop(id: string, force: boolean): Promise<VmView>;
  restart(id: string, force: boolean): Promise<VmView>;
  snapshot(id: string, name: string): Promise<VmSnapshotView>;
  /** `confirm` must be the machine's name. */
  restore(id: string, snapshot: string, confirm: string): Promise<VmView>;
  removeSnapshot(id: string, snapshot: string): Promise<void>;
}

export const vmKey = {
  all: ["vm"] as const,
  list: (envId: string) => ["vm", "list", envId] as const,
  view: (id: string) => ["vm", "view", id] as const,
  images: (envId: string) => ["vm", "images", envId] as const,
};

const live: VMApi = {
  images: async (envId) => arr((await sdk.listVmImages({ ...o, query: { environment: envId } })).data.items),
  list: async (envId) => arr((await sdk.listVms({ ...o, query: { environment: envId } })).data.items),
  start: async (id) => (await sdk.startVm({ ...o, path: { id } })).data,
  stop: async (id, force) => (await sdk.stopVm({ ...o, path: { id }, body: { force } })).data,
  restart: async (id, force) => (await sdk.restartVm({ ...o, path: { id }, body: { force } })).data,
  snapshot: async (id, name) => (await sdk.snapshotVm({ ...o, path: { id }, body: { name } })).data,
  restore: async (id, snapshot, confirm) => (await sdk.restoreVmSnapshot({ ...o, path: { id, snapshot }, body: { confirm } })).data,
  removeSnapshot: async (id, snapshot) => void (await sdk.deleteVmSnapshot({ ...o, path: { id, snapshot } })),
};

const seam = backendOf<VMApi>(live, () => import("@/mock/vm").then((m) => m.mockVM()));
export const vmApi = seam.api;
/** Tests: replace the backend. */
export const setVMApi = seam.setOverride;
