// Point-in-time recovery (core/api/ops_pitr.go): the archive's status and
// timeline, turning it on and off, a base backup now, and queries on a
// restored copy. Its tables and rows go through data/api.ts (ids rst_…).
import type { Result } from "@/data/types";
import * as sdk from "@/gen/api/sdk.gen";
import type * as G from "@/gen/api/types.gen";
import { backendOf, o } from "@/traces/http";
import type { Backup, Problem, Restore } from "../types";

// Pointers come back as null, which the generated schema doesn't say.
export type PitrStatus = Omit<G.PitrStatus, "estimate" | "keep" | "problem"> & { estimate: G.Estimate | null; keep: G.Keep | null; problem: Problem | null };
export type PitrTimeline = G.PitrTimeline;
export type PitrInput = G.PutPitrInBody;
/** pitr.status on env.<id> (core/pitr LiveStatus). */
export type LiveStatus = Pick<PitrStatus, "resourceId" | "state" | "chainId" | "coveredAt" | "earliest" | "problem">;

export interface PitrApi {
  status(envId: string, resourceId: string): Promise<PitrStatus>;
  put(envId: string, resourceId: string, body: PitrInput): Promise<PitrStatus>;
  timeline(envId: string, resourceId: string): Promise<PitrTimeline>;
  base(envId: string, resourceId: string): Promise<Backup>;
  /** Runs one read-only statement on a restored copy. */
  query(restoreId: string, query: string): Promise<Result>;
  startPreview(restoreId: string): Promise<Restore>;
}

const live: PitrApi = {
  status: async (envId, resourceId) => (await sdk.getPitr({ ...o, path: { envId, resourceId } })).data,
  put: async (envId, resourceId, body) => (await sdk.putPitr({ ...o, path: { envId, resourceId }, body })).data,
  timeline: async (envId, resourceId) => (await sdk.getPitrTimeline({ ...o, path: { envId, resourceId } })).data,
  base: async (envId, resourceId) => (await sdk.createPitrBase({ ...o, path: { envId, resourceId } })).data as Backup,
  query: async (id, query) => (await sdk.queryRestore({ ...o, path: { id }, body: { query } })).data as Result,
  startPreview: async (id) => (await sdk.startRestorePreview({ ...o, path: { id } })).data,
};

const b = backendOf<PitrApi>(live, () => import("./mock").then((m) => m.mockPitr()));
export const pitrApi = b.api;
/** Tests: replace the backend. */
export const setPitrApi = b.setOverride;
