// The warm pool of sandboxes (core/api/ops_sandbox_pool.go, D359): what waits
// for the next ones, what that takes, and its templates. Instance admins only.
// Live: sandbox.pool.changed on the topic "nodes". ?mock=1 uses ./mock.ts.
import * as sdk from "@/gen/api/sdk.gen";
import type { PoolNode, SandboxPool, SandboxPoolSet, Template } from "@/gen/api/types.gen";
import { backendOf, o } from "@/traces/http";

export type { PoolNode, SandboxPool, SandboxPoolSet, Template };

export interface PoolApi {
  get(): Promise<SandboxPool>;
  /** What the body leaves out stays. */
  set(body: SandboxPoolSet): Promise<SandboxPool>;
  removeTemplate(id: string): Promise<void>;
}

const live: PoolApi = {
  get: async () => (await sdk.getSandboxPool({ ...o })).data,
  set: async (body) => (await sdk.setSandboxPool({ ...o, body })).data,
  removeTemplate: async (id) => void (await sdk.deleteSandboxTemplate({ ...o, path: { id } })),
};

const b = backendOf<PoolApi>(live, () => import("./mock").then((m) => m.mockPool()));
/** Use this, never `live` or the mock directly. */
export const poolApi = b.api;
/** Tests: replace the backend. */
export const setPoolApi = b.setOverride;
