// The placement REST seam (core/api/ops_placement.go, D356): which machine a
// service's replicas and volumes are on, what it can choose, and moving a
// volume. Live: volume.move.updated and deployment.updated on env.<id>, and
// node.changed on "nodes" (admins). ?mock=1 uses ./placement-mock.ts.
import * as sdk from "@/gen/api/sdk.gen";
import type { DeployMove, EnvironmentPlacement, Look, MoveInBody, MoveTarget, PlacementOptions, PlacementRegion, ReplicaPlace, Restore, ServicePlacement, SwapHere, VolumeCopy, VolumeMovePlan, VolumePlace } from "@/gen/api/types.gen";
import { backendOf, o } from "@/traces/http";

export type { EnvironmentPlacement, Look, MoveTarget, PlacementOptions, PlacementRegion, ReplicaPlace, ServicePlacement, SwapHere, VolumeCopy, VolumePlace };
export type Move = DeployMove;
export type MovePlan = VolumeMovePlan;
export type MoveBody = MoveInBody;

export interface PlacementApi {
  /** on: false with one machine: then nothing about placement is shown or asked for. */
  options(): Promise<PlacementOptions>;
  environment(env: string): Promise<EnvironmentPlacement>;
  /** What Automatic means for a service's swap, on each machine it runs on now (D409). */
  swap(resource: string): Promise<SwapHere[]>;
  plan(env: string, volume: string): Promise<MovePlan>;
  /** confirm: "true", or the volume's name for data "empty". data "backup" answers the restore it started. */
  move(env: string, volume: string, body: MoveBody, confirm: string): Promise<{ move?: Move; restore?: Pick<Restore, "id" | "backupId"> }>;
  cancel(env: string, volume: string): Promise<Move>;
  /** Always what the person confirmed. */
  deleteCopy(env: string, volume: string, node: string): Promise<void>;
}

const live: PlacementApi = {
  options: async () => (await sdk.getPlacementOptions(o)).data,
  environment: async (env) => (await sdk.getEnvironmentPlacement({ ...o, path: { env } })).data,
  swap: async (id) => (await sdk.getResourceSwap({ ...o, path: { id } })).data.machines,
  plan: async (env, id) => (await sdk.planVolumeMove({ ...o, path: { env, id } })).data,
  move: async (env, id, body, confirm) => (await sdk.moveVolume({ ...o, path: { env, id }, body, query: { confirm } })).data,
  cancel: async (env, id) => (await sdk.cancelVolumeMove({ ...o, path: { env, id } })).data,
  deleteCopy: async (env, id, node) => void (await sdk.deleteVolumeCopy({ ...o, path: { env, id, node }, query: { confirm: true } })),
};

const b = backendOf<PlacementApi>(live, () => import("./placement-mock").then((m) => m.mockPlacement()));
/** Use this, never `live` or the mock directly. */
export const placementApi = b.api;
/** Tests: replace the backend. */
export const setPlacementApi = b.setOverride;
