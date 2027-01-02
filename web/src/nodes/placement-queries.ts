// Query cache of placement (D356). The options are asked for once: with one
// machine they say `on: false`, and then nothing else here asks for anything.
// One environment request feeds every card, panel and menu; ./PlacementHost
// keeps all of it current.
import { queryOptions, useQuery } from "@tanstack/react-query";
import { queryClient } from "@/app/queryClient";
import { useEnvHasGpu } from "@/gpu/queries";
import { placementApi, type EnvironmentPlacement, type Move, type MovePlan, type PlacementOptions, type ReplicaPlace, type ServicePlacement, type VolumePlace } from "./placement-api";
import { isLive } from "./placement-logic";

export const pk = {
  all: ["placement"] as const,
  options: ["placement", "options"] as const,
  env: (id: string) => ["placement", "env", id] as const,
  swap: (resource: string) => ["placement", "swap", resource] as const,
  plan: (env: string, volume: string) => ["placement", "plan", env, volume] as const,
};

/** Events keep both answers current. The nodes topic is for admins only, so for members what is older than this is read again when it is next shown. */
const FRESH = 60_000;

export const optionsQuery = queryOptions({
  queryKey: pk.options,
  queryFn: () => placementApi.options(),
  staleTime: (q) => ((q.state.data as PlacementOptions | undefined)?.on ? FRESH : Infinity),
  gcTime: Infinity,
  retry: false,
  retryOnMount: false, // every card asks: a server that does not know the route is asked once
});

export const usePlacementOptions = () => useQuery(optionsQuery);
const isOn = (o: PlacementOptions) => o.on;
/** There is more than one machine. Everything about placement is behind this. */
export const usePlacementOn = () => useQuery({ ...optionsQuery, select: isOn }).data === true;

const envPlacementQuery = (envId: string) => queryOptions({ queryKey: pk.env(envId), queryFn: () => placementApi.environment(envId), staleTime: FRESH, retry: false, retryOnMount: false });

export interface Places {
  replicas: ReplicaPlace[];
  volumes: VolumePlace[];
}
const NOWHERE: Places = { replicas: [], volumes: [] };

const ofDeployment = (services: readonly ServicePlacement[], id: string | undefined) => services.find((s) => s.deploymentId === id);

/** Where a service's replicas and these volumes are. deploymentId: which of its deployments, while a new one takes over. */
export function placesIn(e: EnvironmentPlacement, resourceId: string, volumeIds: readonly string[], deploymentId?: string): Places {
  const own = e.services.filter((s) => s.resourceId === resourceId);
  return { replicas: (ofDeployment(own, deploymentId) ?? own.at(-1))?.replicas ?? [], volumes: e.volumes.filter((v) => volumeIds.includes(v.id)) };
}

/** Something there can wait for a machine: there are several, or a service needs a GPU (D381), which one machine may not have either. */
export function usePlacesOn(envId: string | undefined): boolean {
  const several = usePlacementOn();
  const gpu = useEnvHasGpu(envId);
  return several || gpu;
}

/** The environment's places; undefined while there is one machine, also when there were more a moment ago and the cache still has them. */
function useEnv<T>(envId: string, select: (e: EnvironmentPlacement) => T): T | undefined {
  const on = usePlacesOn(envId);
  const { data } = useQuery({ ...envPlacementQuery(envId), enabled: on && !!envId, select });
  return on ? data : undefined;
}

/** Nobody knows yet where things are: what says so may still come, and waits with a <Hold />. */
export function usePlacesPending(envId: string): boolean {
  const options = usePlacementOptions().isPending;
  const on = usePlacementOn() && !!envId;
  return useQuery({ ...envPlacementQuery(envId), enabled: on }).isPending && (options || on);
}

/** Empty with one machine, and while it loads. */
export const usePlaces = (envId: string, resourceId: string, volumeIds: readonly string[] = [], deploymentId?: string): Places => useEnv(envId, (e) => placesIn(e, resourceId, volumeIds, deploymentId)) ?? NOWHERE;

/** The replicas of exactly this deployment: none for one that ended. */
export const useDeploymentPlaces = (envId: string, deploymentId: string): ReplicaPlace[] => useEnv(envId, (e) => ofDeployment(e.services, deploymentId)?.replicas ?? NOWHERE.replicas) ?? NOWHERE.replicas;

/** Where a volume is; undefined with one machine and before it was made. */
export const useVolumePlace = (envId: string, volumeId: string): VolumePlace | undefined => useEnv(envId, (e) => e.volumes.find((v) => v.id === volumeId) ?? null) ?? undefined;

/** The same from the cache, for menus. */
export const cachedPlace = (envId: string, volumeIds: readonly string[]): VolumePlace | undefined =>
  queryClient.getQueryData<PlacementOptions>(pk.options)?.on ? queryClient.getQueryData<EnvironmentPlacement>(pk.env(envId))?.volumes.find((v) => volumeIds.includes(v.id)) : undefined;

/** While a move runs its events carry the progress; this only catches the ones a dropped connection lost. */
const PLAN_AGAIN = 5_000;

export const useMovePlan = (envId: string, volumeId: string, open: boolean) =>
  useQuery({ queryKey: pk.plan(envId, volumeId), queryFn: () => placementApi.plan(envId, volumeId), enabled: open, retry: false, staleTime: 0, refetchInterval: (q) => (q.state.data?.move ? PLAN_AGAIN : false) });

/** Puts what a move's event or answer said everywhere it is shown. */
export function applyMove(m: Move) {
  const env = m.environmentId;
  const move = isLive(m) ? m : undefined;
  queryClient.setQueryData<EnvironmentPlacement>(pk.env(env), (e) => e && { ...e, volumes: e.volumes.map((v) => (m.volumes.some((x) => x.id === v.id) ? { ...v, move, state: move ? "moving" : "ready" } : v)) });
  for (const v of m.volumes) queryClient.setQueryData<MovePlan>(pk.plan(env, v.id), (p) => p && { ...p, move });
  if (!move) void readPlacement();
}

/** Reads everything about places again; cancelRefetch false: one request, however many ask. */
export const readPlacement = () => queryClient.invalidateQueries({ queryKey: pk.all }, { cancelRefetch: false });
export const readEnvPlacement = (envId: string) => queryClient.invalidateQueries({ queryKey: pk.env(envId) }, { cancelRefetch: false });
