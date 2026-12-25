// Query cache of the Instances page. The list comes from this Kild; every
// instance is asked by its own query, so one that hangs holds up nobody else.
import { useQueries, useQuery } from "@tanstack/react-query";
import { useEffect } from "react";
import { queryClient } from "@/app/queryClient";
import { useTopic } from "@/live/LiveProvider";
import { useIsAdmin } from "@/nodes/queries";
import { getSetting, useSetting } from "@/settings/store";
import { useDebounced } from "@/templates/queries";
import { peersApi, remoteApi, type DoctorSummary, type InstanceAlerts, type InstanceHit, type PeerList, type PeerToken, type PeerView } from "./api";
import { qk, sessionQuery } from "@/api/queries";
import type { Session } from "@/api/types";
import { hitLink, isStatus, NOT_UNDERSTOOD, readAlerts, readDoctor, readHits, readInfo, whyBlocked, wordsOf, type Asked } from "./logic";

export const pk = {
  all: ["peers"] as const,
  list: ["peers", "list"] as const,
  origins: ["peers", "origins"] as const,
  alerts: ["peers", "alerts"] as const,
  link: (id: string) => ["peers", "link", id] as const,
  /** What the instance itself said. Not under list: an event about one asks only that one again. */
  asked: (id: string) => ["peers-asked", id] as const,
  doctor: (id: string, me: string) => ["peers-doctor", id, me] as const, // what one person may see is not for the next in this tab
};

export { useIsAdmin };
export const usePeerList = (enabled: boolean) => useQuery({ queryKey: pk.list, queryFn: () => peersApi.list(), enabled, retry: false, staleTime: 60_000 });
/** This instance's own alerts, for its card. */
export function useOwnAlerts(enabled: boolean) {
  const every = useSetting("peers.poll.interval") as number;
  return useQuery({ queryKey: pk.alerts, queryFn: () => peersApi.alerts(), enabled, retry: false, refetchInterval: every });
}
export const useOrigins = (enabled: boolean) => useQuery({ queryKey: pk.origins, queryFn: () => peersApi.origins(), enabled, retry: false });

/** Your tokens live here, in this tab's memory, and nowhere else in the browser. */
const tokens = new Map<string, Promise<PeerToken>>();
let owner: string | undefined;
/** Who is signed in to this Kild in this tab. */
export const whoami = () => queryClient.getQueryData<Session | null>(qk.session)?.user.id;
/** The same for a render: a cache key made with it changes when somebody else signs in. */
const useMe = () => useQuery(sessionQuery).data?.user.id ?? "";
/** They are one person's: whoever signs in after them in this tab starts with none. */
function mine() {
  const me = whoami();
  if (me !== owner) tokens.clear();
  owner = me;
  return tokens;
}
export function forgetToken(id: string) {
  tokens.delete(id);
}
function readToken(id: string) {
  const t = peersApi.token(id);
  tokens.set(id, t);
  t.catch(() => tokens.get(id) === t && tokens.delete(id));
  return t;
}
/** The server renews it when it is about to run out, so then it is read again. */
export const tokenOf = (id: string): Promise<PeerToken> => (mine().get(id) ?? readToken(id)).then((x) => (Date.parse(x.expiresAt) - Date.now() > 60_000 ? x : readToken(id)));

/** Runs fn with your token there. A refused token is fetched once more (it may have been renewed), then given up. */
export async function withToken<T>(id: string, fn: (t: PeerToken) => Promise<T>): Promise<T> {
  try {
    return await fn(await tokenOf(id));
  } catch (e) {
    if (!isStatus(e, 401)) throw e;
    forgetToken(id);
    return fn(await tokenOf(id));
  }
}

/** withToken, once the instance that was added is the one that answers. */
export async function guarded<T>(v: PeerView, fn: (t: PeerToken) => Promise<T>): Promise<T> {
  const h = await remoteApi.health(v.peer.url);
  if (h.instance !== v.peer.instanceId) throw new Error("Another Kild answers there, so your access was not sent to it");
  return withToken(v.peer.id, fn);
}

const code = (e: unknown) => (e as { code?: string }).code;
const here = () => ({ origin: location.origin, secure: location.protocol === "https:" });

/** One round: who is there, then what they show you. Never throws for what an instance does. */
export async function askPeer(v: PeerView, signal?: AbortSignal): Promise<Asked> {
  const p = v.peer;
  if (!v.access.signedIn) return { state: v.access.as ? "signed_out" : "sign_in" };
  const start = performance.now();
  try {
    const h = await remoteApi.health(p.url, signal);
    if (typeof h.instance !== "string" || !h.instance) return { state: "old", why: `It runs Kild ${h.version}, which knows nothing of Instances pages. Update it there: sudo kild update` };
    if (h.instance !== p.instanceId) return { state: "changed", why: "It is not the instance that was added, so your access was not sent to it. If that is right, remove this card and add it again." };
    const [answer, alerts] = await Promise.all([
      withToken(p.id, (t) => remoteApi.get<unknown>(t, "/v1/instance", { signal })),
      withToken(p.id, (t) => remoteApi.get<unknown>(t, "/v1/instance/alerts", { signal })).then(
        (x): { alerts?: InstanceAlerts; alertsProblem?: string } => {
          const alerts = readAlerts(x);
          return alerts ? { alerts } : { alertsProblem: NOT_UNDERSTOOD };
        },
        (e: unknown) => {
          if (isStatus(e, 401)) throw e;
          return { alertsProblem: isStatus(e, 403) ? "You did not allow seeing projects and alerts when you signed in there." : isStatus(e, 404) ? "It is too old to list its alerts." : wordsOf(e) };
        },
      ),
    ]);
    const info = readInfo(answer);
    if (!info) return { state: "old", why: NOT_UNDERSTOOD };
    return { state: "ok", info, ...alerts, ms: Math.round(performance.now() - start) };
  } catch (e) {
    if (signal?.aborted) throw e;
    if (isStatus(e, 401) || code(e) === "signed_out" || code(e) === "not_signed_in") return { state: "signed_out" };
    if (isStatus(e, 404)) return { state: "old", why: "It does not know this page's questions. Update it there: sudo kild update" };
    if (!isStatus(e, 0)) return { state: "down", why: wordsOf(e) };
  }
  // This browser gets nothing. Does this server?
  try {
    const seen = await peersApi.check(p.id);
    putPeer(seen);
    return seen.peer.state.up ? { state: "blocked", ...whyBlocked(v, here()) } : { state: "down", why: seen.peer.state.problem ?? "" };
  } catch (e) {
    return { state: "down", why: wordsOf(e) };
  }
}

/** The card of every instance, asked again every peers.poll.interval while the page is open. Signed out: not asked again. */
export function useAsked(items: PeerView[]) {
  const every = useSetting("peers.poll.interval");
  const me = useMe();
  return useQueries({
    queries: items.map((v) => ({
      queryKey: [...pk.asked(v.peer.id), me, v.access.signedIn, v.access.expiresAt ?? ""],
      queryFn: ({ signal }: { signal: AbortSignal }) => askPeer(v, signal),
      retry: false,
      refetchInterval: (q: { state: { data?: Asked } }) => (q.state.data && ["signed_out", "sign_in", "changed"].includes(q.state.data.state) ? false : (every as number)),
    })),
  });
}

/** Its own checks, for its admins. They take a while there, so not with every round. */
export const useDoctor = (v: PeerView, on: boolean) =>
  useQuery({
    queryKey: pk.doctor(v.peer.id, useMe()),
    queryFn: (): Promise<DoctorSummary> => guarded(v, (t) => remoteApi.get<unknown>(t, "/v1/admin/doctor?group=host&group=components", { timeout: getSetting("peers.slow_timeout") })).then(readDoctor),
    enabled: on,
    retry: false,
    staleTime: 5 * 60_000,
  });

export function putPeer(v: PeerView) {
  queryClient.setQueryData<PeerList>(pk.list, (l) => l && { ...l, items: l.items.some((x) => x.peer.id === v.peer.id) ? l.items.map((x) => (x.peer.id === v.peer.id ? v : x)) : [...l.items, v] });
}
export const askAgain = (id: string) => queryClient.invalidateQueries({ queryKey: pk.asked(id) });
export const readList = () => queryClient.invalidateQueries({ queryKey: pk.all });

/** Keeps the list current while mounted. */
export function usePeersLive(on: boolean) {
  useTopic(on ? "instance" : null, (ev) => {
    if (ev.kind === "peer.updated" || ev.kind === "peer.deleted") void readList();
  });
}

export interface FoundThere extends InstanceHit {
  instance: string;
  link: string;
}
/** Projects and services of the other instances by name: each has peers.search.timeout, and one that is silent is left out. */
export async function searchThere(items: PeerView[], q: string, signal?: AbortSignal): Promise<FoundThere[]> {
  const timeout = getSetting("peers.search.timeout") as number;
  const limit = getSetting("peers.search.limit") as number;
  const all = await Promise.all(
    items
      .filter((v) => v.access.signedIn && v.access.scopes.includes("project:read"))
      .map(async (v) => {
        try {
          const until = AbortSignal.any([AbortSignal.timeout(timeout), ...(signal ? [signal] : [])]); // for both questions
          const h = await remoteApi.health(v.peer.url, until);
          if (h.instance !== v.peer.instanceId) return [];
          const r = await withToken(v.peer.id, (t) => remoteApi.get<unknown>(t, `/v1/instance/search?limit=${limit}&q=${encodeURIComponent(q)}`, { signal: until }));
          return readHits(r).slice(0, limit).map((h) => ({ ...h, instance: v.peer.name, link: hitLink(v.peer.url, h) }));
        } catch {
          return [];
        }
      }),
  );
  return all.flat();
}

export function useSearchThere(q: string) {
  const admin = useIsAdmin() === true;
  const me = useMe();
  const list = usePeerList(admin).data;
  const text = useDebounced(q.trim(), useSetting("peers.search.debounce") as number);
  const on = admin && !!list?.enabled && text.length > 1 && list.items.some((v) => v.access.signedIn);
  return useQuery({ queryKey: ["peers-search", me, text], queryFn: ({ signal }) => searchThere(list!.items, text, signal), enabled: on, retry: false, staleTime: 30_000 }).data ?? [];
}

/** Read once per open of the page: whoever signs in or out elsewhere shows up here too. */
export function useFreshList(on: boolean) {
  useEffect(() => {
    if (on) void readList();
  }, [on]);
}
