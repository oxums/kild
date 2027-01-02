// The GPU REST seam (core/api/ops_gpu.go, D381): the GPUs of all machines with
// who has them, and what a service can ask for. Who may not use GPUs hears
// nothing about machines or other services. ?mock=1 uses ./mock.ts.
import * as sdk from "@/gen/api/sdk.gen";
import type { GpuMachine, GpuModel, GpuOptions, GpuUse, GpuView } from "@/gen/api/types.gen";
import { backendOf, o } from "@/traces/http";

export type { GpuMachine, GpuModel, GpuOptions, GpuUse, GpuView };

/** config.gpu: how many for each replica, and whose. Count 0: none. */
export interface GpuValue {
  count?: number;
  vendor?: GpuView["vendor"] | "";
  model?: string;
}

export interface GpusApi {
  /** history: also how busy each one was in every minute of the last hour. */
  list(history?: boolean): Promise<GpuMachine[]>;
  /** What there is for a service, and what would happen with this choice. */
  options(project: string, ask: { environment?: string; service?: string; replicas?: number } & GpuValue): Promise<GpuOptions>;
}

const live: GpusApi = {
  list: async (history) => (await sdk.listGpus({ ...o, query: { history } })).data.machines,
  options: async (id, { vendor, model, ...ask }) => (await sdk.getGpuOptions({ ...o, path: { id }, query: { ...ask, vendor: vendor || undefined, model: model || undefined } })).data,
};

const b = backendOf<GpusApi>(live, () => import("./mock").then((m) => m.mockGpus()));
/** Use this, never `live` or the mock directly. */
export const gpusApi = b.api;
/** Tests: replace the backend. */
export const setGpusApi = b.setOverride;
