// Superuser setup (core/api/ops_superuser.go): how to get into an app the first
// time. GET without reveal lists what was found (not audited); reveal=true and
// run carry the values and are audited. Values live only in the answer: never
// in a query key, the URL (beyond the reveal flag), the cache or storage.
import * as sdk from "@/gen/api/sdk.gen";
import type { SuperuserSourceView, SuperuserView } from "@/gen/api/types.gen";
import { backendOf, o } from "@/traces/http";

export type { SuperuserSourceView, SuperuserView };

export interface SuperuserApi {
  get(resourceId: string, opts?: { reveal?: boolean }): Promise<SuperuserView>;
  /** Runs a command source (default: the first); the answer is always revealed. */
  run(resourceId: string, index?: number): Promise<SuperuserView>;
}

const live: SuperuserApi = {
  get: async (id, { reveal } = {}) => (await sdk.getSuperuser({ ...o, path: { id }, query: reveal ? { reveal: true } : undefined })).data,
  run: async (id, index) => (await sdk.runSuperuserCommand({ ...o, path: { id }, body: index === undefined ? {} : { index } })).data,
};

const backend = backendOf(live, () => import("@/mock/superuser").then((m) => m.mockSuperuser()));
export const superuserApi = backend.api;
export const setSuperuserOverride = backend.setOverride;

/** The unrevealed status only: revealed answers stay in component state. */
export const superuserKey = (resourceId: string) => ["superuser", resourceId] as const;

