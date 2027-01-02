// What a machine needs to have (D514): the question to the server which nodes
// have that now (core/api/ops_node_match.go). ?mock=1 uses ./mock.ts.
import * as sdk from "@/gen/api/sdk.gen";
import type { MatchNeed as Need, NodeMatch } from "@/gen/api/types.gen";
import { backendOf, o } from "@/traces/http";

export type { Need, NodeMatch };
export type NeedType = Need["type"];
/** A need that had better be met, or a measurement of which more is better. */
export type Wish = Need | Measurement;
export type Measurement = "ramFree" | "swapFree" | "cpuFree" | "diskFree" | "diskIOFree" | "networkFree" | "gpuFree" | "gpuMemoryFree" | "fewestSteps" | "fastest";

export interface NeedOptions {
  default?: "roundrobin" | "random" | "fewestSteps";
  resourcesFreeType?: "percentage" | "amount";
  significant?: string;
  wait?: string;
  ifNone?: "fail" | "any";
}
export interface Needs {
  required?: Need[];
  prefers?: Wish[];
  preferOptions?: NeedOptions;
}
/** environment: whose services the needs are about; whoever may edit it can ask. Without it: admins. service: only nodes it runs on. */
export interface Scope {
  environment?: string;
  service?: string;
}

export interface NeedsApi {
  match(needs: Needs, scope: Scope): Promise<NodeMatch>;
}

const live: NeedsApi = {
  match: async (needs, scope) => (await sdk.matchNodes({ ...o, body: { ...needs, ...scope } })).data,
};

const b = backendOf<NeedsApi>(live, () => import("./mock").then((m) => m.mockNeeds()));
/** Use this, never `live` or the mock directly. */
export const needsApi = b.api;
/** Tests: replace the backend. */
export const setNeedsApi = b.setOverride;
