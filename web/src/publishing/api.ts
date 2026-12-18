// How Kild publishes generated names (D126, core/api/ops_publishing.go): the
// publishers (the router, every n/cf and n/ts) with the base each makes names
// under, a dry-run check, setting the defaults (net.publish.via,
// net.publish.sandbox_ports) and moving generated domains to a new base.
// ?mock=1 uses ./mock.ts.
import * as sdk from "@/gen/api/sdk.gen";
import type {
  CheckPublishingData,
  MigratePublishingData,
  PublishCheck,
  PublishCreate,
  PublisherView,
  PublishingView,
  PublishMove,
  PublishProblem,
  PublishStale,
  SetPublishingData,
} from "@/gen/api/types.gen";
import { arr, backendOf, o } from "@/traces/http";

export type { PublishCheck, PublishCreate, PublisherView, PublishingView, PublishMove, PublishProblem, PublishStale };
// Named by operation, not by hey-api's numbered body types (PutInBody2…), which shift when another operation is added.
export type PublishCheckBody = CheckPublishingData["body"];
export type PublishSetBody = SetPublishingData["body"];
export type PublishMigrateBody = MigratePublishingData["body"];

/** The scope the defaults are read at (the query of GET /v1/publishing). */
export interface PublishChain {
  workspaceId?: string;
  projectId?: string;
  environmentId?: string;
}

export interface PublishingApi {
  get(chain: PublishChain): Promise<PublishingView>;
  /** A dry run (admins); may take up to net.publish.check_timeout. */
  check(body: PublishCheckBody): Promise<{ ok: boolean; checks: PublishCheck[] }>;
  set(body: PublishSetBody): Promise<{ publishing: PublishingView; checks: PublishCheck[] }>;
  migrate(body: PublishMigrateBody): Promise<{ changes: PublishMove[]; staged: string[] }>;
}

/** Huma lists may be null: every list here is an array. */
export const normView = (v: PublishingView): PublishingView => ({
  ...v,
  publishers: arr(v.publishers).map((p) => ({ ...p, problems: arr(p.problems) })),
  stale: v.stale ? { ...v.stale, from: arr(v.stale.from) } : undefined,
});

const live: PublishingApi = {
  get: async (chain) => normView((await sdk.getPublishing({ ...o, query: chain })).data),
  check: async (body) => {
    const r = (await sdk.checkPublishing({ ...o, body })).data;
    return { ok: r.ok, checks: arr(r.checks) };
  },
  set: async (body) => {
    const r = (await sdk.setPublishing({ ...o, body })).data;
    return { publishing: normView(r.publishing), checks: arr(r.checks) };
  },
  migrate: async (body) => {
    const r = (await sdk.migratePublishing({ ...o, body })).data;
    return { changes: arr(r.changes), staged: arr(r.staged) };
  },
};

const b = backendOf<PublishingApi>(live, () => import("./mock").then((m) => m.mockPublishingApi()));
/** Use this, never `live` or the mock directly. */
export const publishingApi = b.api;
/** Tests: replace the backend. */
export const setPublishingApi = b.setOverride;

export const publishingKeys = {
  all: ["publishing"] as const,
  view: (chain: PublishChain) => ["publishing", "view", chain] as const,
};
