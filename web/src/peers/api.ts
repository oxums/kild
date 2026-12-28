// The Instances page's two seams (D377). peersApi is this Kild: the list, your
// own access to each instance, watching (core/api/ops_peers.go). remoteApi is
// another Kild, asked by this browser itself with your token there; what it may
// be asked is fixed over there (core/auth/peer.go).
//
// Nothing another instance answers is trusted: no cookie and no referrer go
// along, no redirect is followed, time and size are bounded, and its texts are
// only ever drawn as text. ?mock=1 uses ./mock.ts, loaded on first use.
import { ApiError } from "@/api/api";
import { toApiError } from "@/api/http";
import type { AllowedOrigin, InstanceAlert, InstanceAlerts, InstanceHit, InstanceInfo, Peer, PeerAccess, PeerFound, PeerLeft, PeerLinking, PeerProbe, PeerToken, PeerView } from "@/gen/api/types.gen";
import * as sdk from "@/gen/api/sdk.gen";
import { getSetting } from "@/settings/store";
import { backendOf, o } from "@/traces/http";
import { NOT_UNDERSTOOD } from "./logic";

export type { AllowedOrigin, InstanceAlert, InstanceAlerts, InstanceHit, InstanceInfo, Peer, PeerAccess, PeerFound, PeerLeft, PeerLinking, PeerProbe, PeerToken, PeerView };
export interface PeerList {
  enabled: boolean;
  self: InstanceInfo;
  items: PeerView[];
}

export interface PeersApi {
  list(): Promise<PeerList>;
  /** Which Kild is there; keeps nothing. */
  look(address: string): Promise<PeerFound>;
  add(address: string, name?: string): Promise<PeerView>;
  rename(id: string, name: string): Promise<PeerView>;
  /** Answers which tokens over there could not be revoked. */
  remove(id: string, name: string): Promise<PeerLeft[]>;
  link(id: string): Promise<PeerLinking>;
  linking(id: string): Promise<PeerLinking>;
  token(id: string): Promise<PeerToken>;
  check(id: string): Promise<PeerView>;
  watch(id: string, on: boolean): Promise<PeerView>;
  addProbe(id: string, token: string): Promise<PeerView>;
  removeProbe(id: string, probe: string): Promise<PeerView>;
  /** What is wrong here, as you see it. */
  alerts(): Promise<InstanceAlerts>;
  nameSelf(name: string): Promise<InstanceInfo>;
  origins(): Promise<AllowedOrigin[]>;
  cutOff(origin: string): Promise<void>;
}

const live: PeersApi = {
  list: async () => (await sdk.listPeers(o)).data as PeerList,
  look: async (address) => (await sdk.lookAtPeer({ ...o, body: { address } })).data,
  add: async (address, name) => (await sdk.addPeer({ ...o, body: { address, name } })).data,
  rename: async (id, name) => (await sdk.renamePeer({ ...o, path: { id }, body: { name } })).data,
  remove: async (id, confirm) => (await sdk.removePeer({ ...o, path: { id }, query: { confirm } })).data.left,
  link: async (id) => (await sdk.linkPeer({ ...o, path: { id } })).data,
  linking: async (id) => (await sdk.getPeerLink({ ...o, path: { id } })).data,
  token: async (id) => (await sdk.getPeerToken({ ...o, path: { id } })).data,
  check: async (id) => (await sdk.checkPeer({ ...o, path: { id } })).data,
  watch: async (id, watch) => (await sdk.watchPeer({ ...o, path: { id }, body: { watch } })).data,
  addProbe: async (id, token) => (await sdk.addPeerProbe({ ...o, path: { id }, body: { token } })).data,
  removeProbe: async (id, probeId) => (await sdk.removePeerProbe({ ...o, path: { id, probeId } })).data,
  alerts: async () => (await sdk.listInstanceAlerts(o)).data,
  nameSelf: async (name) => (await sdk.nameInstance({ ...o, body: { name } })).data,
  origins: async () => (await sdk.listAllowedOrigins(o)).data.items,
  cutOff: async (origin) => void (await sdk.removeAllowedOrigin({ ...o, query: { origin, confirm: true } })),
};

// The mock of the sign-in marks the cards that have to do with it.
const b = backendOf<PeersApi>(live, () => Promise.all([import("./mock"), import("./signin/mock")]).then(([m, s]) => (s.mockSignIn(), m.mockPeers().here)));
/** Use this, never `live` or the mock directly. */
export const peersApi = b.api;
/** Tests: replace the backend. */
export const setPeersApi = b.setOverride;

// ---------------------------------------------------------------- another Kild

export interface DoctorSummary {
  checks: { id: string; title: string; status: string; value?: string; detail?: string; fix?: string }[];
}

export interface RemoteApi {
  /** Who is there. Sent without the token: it decides whether the token goes. */
  health(url: string, signal?: AbortSignal): Promise<{ version: string; instance?: string }>;
  /** Did somebody there start the sign-in with this code? The approval page asks, of whoever a sign-in says it is from. */
  started(url: string, code: string): Promise<boolean>;
  get<T>(t: PeerToken, path: string, opts?: { timeout?: number; signal?: AbortSignal }): Promise<T>;
  post<T>(t: PeerToken, path: string, body: unknown, opts?: { timeout?: number }): Promise<T>;
}

/** The answer's text, read only up to `most` bytes. */
async function readUpTo(res: Response, most: number): Promise<string> {
  const r = res.body?.getReader();
  if (!r) return "";
  const parts: Uint8Array[] = [];
  let n = 0;
  for (;;) {
    const { done, value } = await r.read();
    if (done) break;
    n += value.byteLength;
    if (n > most) {
      void r.cancel();
      throw new ApiError(502, "Its answer is too long", "It sent more than peers.max_answer_bytes allows, so this page stopped reading. A Kild never does that here.", "too_big");
    }
    parts.push(value);
  }
  return new TextDecoder().decode(await new Blob(parts as BlobPart[]).arrayBuffer());
}

export async function ask<T>(url: string, path: string, init: { method?: string; token?: string; body?: unknown; timeout?: number; signal?: AbortSignal } = {}): Promise<T> {
  const headers: Record<string, string> = { Accept: "application/json" };
  if (init.token) headers.Authorization = `Bearer ${init.token}`;
  if (init.body !== undefined) headers["Content-Type"] = "application/json";
  if (init.method === "POST") headers["Idempotency-Key"] = crypto.randomUUID();
  const stop = AbortSignal.timeout(init.timeout ?? getSetting("peers.timeout"));
  let text: string;
  let res: Response;
  try {
    res = await fetch(url + path, {
      method: init.method ?? "GET",
      headers,
      body: init.body === undefined ? undefined : JSON.stringify(init.body),
      mode: "cors",
      credentials: "omit",
      cache: "no-store",
      redirect: "error",
      referrerPolicy: "no-referrer",
      signal: init.signal ? AbortSignal.any([stop, init.signal]) : stop,
    });
    text = await readUpTo(res, getSetting("peers.max_answer_bytes"));
  } catch (e) {
    if (e instanceof ApiError) throw e;
    if (init.signal?.aborted) throw e;
    // A browser never says which: nothing there, a refused origin, a certificate, a blocked private address.
    throw new ApiError(0, "This browser gets no answer from it", stop.aborted ? "It took longer than peers.timeout." : undefined, stop.aborted ? "timeout" : "no_answer");
  }
  let body: unknown;
  try {
    body = JSON.parse(text);
  } catch {
    throw new ApiError(res.ok ? 502 : res.status, "Something else answers there", "What came back is not from a Kild. A login page or a proxy may stand in front of it.", "not_kild");
  }
  if (!res.ok) throw toApiError(body, res);
  return body as T;
}

const liveRemote: RemoteApi = {
  health: (url, signal) => ask(url, "/v1/health", { signal }),
  started: async (url, code) => {
    const a = await ask<{ asked?: unknown } | null>(url, `/v1/peers/asked?code=${encodeURIComponent(code)}`);
    if (typeof a?.asked !== "boolean") throw new Error(NOT_UNDERSTOOD);
    return a.asked;
  },
  get: (t, path, opts) => ask(t.url, path, { token: t.token, ...opts }),
  post: (t, path, body, opts) => ask(t.url, path, { method: "POST", token: t.token, body, ...opts }),
};
const r = backendOf<RemoteApi>(liveRemote, () => import("./mock").then((m) => m.mockPeers().there));
export const remoteApi = r.api;
export const setRemoteApi = r.setOverride;

