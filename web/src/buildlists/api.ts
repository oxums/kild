// Build Lists REST seam (core/api/ops_build_lists.go, D493): which machines
// build, how the next one is picked, and where the next build would run. Live:
// build.list.updated and config.changed (build.list) on config.<scope>[.<id>],
// node.changed on "nodes" (admins). ?mock=1 uses ./mock.ts.
import { keepPreviousData, useQuery, useQueryClient } from "@tanstack/react-query";
import * as sdk from "@/gen/api/sdk.gen";
import { queryClient } from "@/app/queryClient";
import type { BuildElsewhere, BuildElsewhereMachine, BuildList, BuildListIn, BuildListPlace, BuildListsView, BuildListUse, BuildListView, BuildMachineOption, BuildWhere, BuildWhy } from "@/gen/api/types.gen";
import { useTopic } from "@/live/LiveProvider";
import { backendOf, o } from "@/traces/http";

export type { BuildElsewhere, BuildElsewhereMachine, BuildWhy, BuildList, BuildListIn, BuildListPlace, BuildListsView, BuildListUse, BuildListView, BuildMachineOption, BuildWhere };
export type Strategy = BuildList["strategy"];

/** The setting that says which list is used. */
export const LIST_KEY = "build.list";

/** Where one looks from. */
export interface At {
  environmentId?: string;
  projectId?: string;
  workspaceId?: string;
}

export interface Draft {
  list: BuildListIn;
  /** The list it is a change of. */
  id?: string;
  workspaceId?: string;
  serviceId?: string;
}

export interface BuildListsApi {
  list(at: At, uses: boolean): Promise<BuildListsView>;
  create(list: BuildListIn): Promise<BuildList>;
  update(id: string, revision: number, list: BuildListIn): Promise<BuildList>;
  /** Asks first when something uses it: 428 with what. */
  remove(id: string, confirm: boolean): Promise<void>;
  preview(d: Draft): Promise<BuildWhere>;
  service(id: string): Promise<BuildWhere>;
  /** Every machine one build of a service could be sent to. */
  elsewhere(id: string): Promise<BuildElsewhere>;
  /** How the machine of a deployment's build was picked, null when nobody had a choice. */
  why(deploymentId: string): Promise<BuildWhy | null>;
}

const live: BuildListsApi = {
  list: async (at, uses) => (await sdk.listBuildLists({ ...o, query: { ...at, uses: uses || undefined } })).data,
  create: async (body) => (await sdk.createBuildList({ ...o, body })).data,
  update: async (id, revision, body) => (await sdk.updateBuildList({ ...o, path: { id }, query: { revision }, body })).data,
  remove: async (id, confirm) => void (await sdk.deleteBuildList({ ...o, path: { id }, query: { confirm: confirm || undefined } })),
  preview: async (body) => (await sdk.previewBuildList({ ...o, body })).data,
  service: async (id) => (await sdk.getServiceBuildMachine({ ...o, path: { id } })).data,
  elsewhere: async (id) => (await sdk.listServiceBuildMachines({ ...o, path: { id } })).data,
  why: async (id) => (await sdk.getDeployment({ ...o, path: { id } })).data.buildWhy ?? null,
};

const b = backendOf<BuildListsApi>(live, () => import("./mock").then((m) => m.mockBuildLists()));
/** Use this, never `live` or the mock directly. */
export const buildListsApi = b.api;
/** Tests: replace the backend. */
export const setBuildListsApi = b.setOverride;

export const blk = {
  all: ["build-lists"] as const,
  list: (at: At, uses: boolean) => ["build-lists", "list", at.environmentId ?? "", at.projectId ?? "", at.workspaceId ?? "", uses] as const,
  preview: (d: Draft) => ["build-lists", "where", d] as const,
  service: (id: string) => ["build-lists", "where", id] as const,
  elsewhere: (id: string) => ["build-lists", "elsewhere", id] as const,
  why: (deploymentId: string, node: string) => ["build-why", deploymentId, node] as const,
};

/** What is free on the machines changes all the time: an older answer is read again when it is next shown. */
const FRESH = 10_000;

export function useBuildLists(at: At, uses = false, enabled = true) {
  const qc = useQueryClient();
  const q = useQuery({ queryKey: blk.list(at, uses), queryFn: () => buildListsApi.list(at, uses), enabled, staleTime: FRESH, retry: false });
  const on = (ev: { kind: string; id: string }) => {
    if (ev.kind === "build.list.updated" || ev.kind === "node.changed" || (ev.kind === "config.changed" && ev.id === LIST_KEY)) void qc.invalidateQueries({ queryKey: blk.all });
  };
  const ws = q.data?.places.find((p) => p.scope === "workspace")?.scopeId;
  useTopic(enabled ? "config.instance" : null, on);
  useTopic(enabled && ws ? `config.workspace.${ws}` : null, on);
  useTopic(enabled && at.projectId ? `config.project.${at.projectId}` : null, on);
  useTopic(enabled && at.environmentId ? `config.environment.${at.environmentId}` : null, on);
  useTopic(enabled ? "nodes" : null, on);
  return q;
}

/** Where a build by this list would run now. The last answer stays while the next one comes. */
export const useWhere = (d: Draft | undefined) =>
  useQuery({ queryKey: blk.preview(d ?? { list: { name: "" } }), queryFn: () => buildListsApi.preview(d!), enabled: !!d, staleTime: FRESH, retry: false, placeholderData: keepPreviousData });

export const useServiceWhere = (id: string | undefined, enabled = true) => useQuery({ queryKey: blk.service(id ?? ""), queryFn: () => buildListsApi.service(id!), enabled: enabled && !!id, staleTime: FRESH, retry: false });

/** What was last read of the machines: for a menu, which cannot wait for it. */
export const offers = () => queryClient.getQueriesData<BuildListsView>({ queryKey: ["build-lists", "list"] }).find(([, v]) => v?.offered)?.[1];

/** Whether there is more than one machine to build on. False until that is known: with one machine nobody sees any of this. */
export const useOffered = (environmentId: string | undefined) => useBuildLists({ environmentId }, false, !!environmentId).data?.offered ?? false;

/** Why an image is or was built where it is. It stays as it is for a machine, so it is read once. */
export const useBuildWhy = (deploymentId: string, node: string | undefined) => useQuery({ queryKey: blk.why(deploymentId, node ?? ""), queryFn: () => buildListsApi.why(deploymentId), enabled: !!node, staleTime: Infinity, retry: false });
