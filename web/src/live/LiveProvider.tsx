// React bindings for the LiveClient that app/boot.ts created.
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { createContext, use, useEffect, useRef, useSyncExternalStore, type ReactNode } from "react";
import { envQuery, qk, sessionQuery } from "@/api/queries";
import type { EnvironmentView, ID } from "@/api/types";
import type { Event } from "@/gen/kild/live/v1/live_pb";
import { liveClient, type LiveClient, type LiveStatus } from "./client";
import { connectLiveToQueries } from "./sync";
import { api } from "@/api/api";
import { getSetting } from "@/settings/store";
import { metricsStore } from "./stores";

const LiveContext = createContext<LiveClient | null>(null);

/** Always-on topics: setting changes for this user and the instance. */
const GLOBAL_TOPICS = ["config.user", "config.instance"];

export function LiveProvider({ children, client }: { children: ReactNode; client?: LiveClient }) {
  const c = client ?? liveClient();
  const qc = useQueryClient();

  useEffect(() => {
    if (!c) return;
    const offSync = connectLiveToQueries(c, qc);
    const offTopics = c.subscribe(GLOBAL_TOPICS);
    // The session the socket was opened with is over. This browser may have
    // another by now (a changed password renews it), so the server is asked;
    // without one the router sends the user to sign in. Once a session is
    // back, reconnect.
    const offAuth = c.onAuthExpired(() => void qc.fetchQuery({ ...sessionQuery, staleTime: 0 }).catch(() => qc.setQueryData(qk.session, null)));
    const offCache = qc.getQueryCache().subscribe((e) => {
      if (e.type === "updated" && e.query.queryKey[0] === "session" && e.query.state.data && !c.connected) c.retry();
    });
    // Signed out (setup, sign-in): no socket, the server would refuse it. The
    // session watcher above starts it as soon as someone signs in.
    if (qc.getQueryData(qk.session)) c.start();
    return () => {
      offSync();
      offTopics();
      offAuth();
      offCache();
    };
  }, [c, qc]);

  return <LiveContext value={c}>{children}</LiveContext>;
}

/** The app's LiveClient (null before boot, e.g. in isolated tests). */
export function useLiveClient(): LiveClient | null {
  return use(LiveContext) ?? liveClient();
}

const noop = () => () => {};

export function useLiveStatus(): LiveStatus {
  const c = useLiveClient();
  return useSyncExternalStore(c ? c.subscribeStatus : noop, () => c?.status ?? "connecting");
}

/**
 * Subscribes to a topic while mounted. With `onEvent`, also receives its
 * events (the latest callback is used; no need to memoise it).
 */
export function useTopic(topic: string | null | undefined, onEvent?: (ev: Event) => void, fromSeq?: number): void {
  const c = useLiveClient();
  const cb = useRef(onEvent);
  useEffect(() => {
    cb.current = onEvent;
  });
  const wantsEvents = !!onEvent;
  useEffect(() => {
    if (!c || !topic) return;
    const unsub = c.subscribe(topic, fromSeq);
    const off = wantsEvents ? c.on(topic, (ev) => ev.topic === topic && cb.current?.(ev)) : undefined;
    return () => {
      off?.();
      unsub();
    };
  }, [c, topic, wantsEvents, fromSeq]);
}

/** Live data for one environment: its events (resumed from the cached view's seq), metrics and wire traffic. */
export function useEnvLive(envId: ID | null | undefined): void {
  const c = useLiveClient();
  const qc = useQueryClient();
  // The env topic waits for the snapshot so it can resume from its seq: no gap
  // between the snapshot and the first live event. Metrics start at once.
  const loaded = !!useQuery({ ...envQuery(envId ?? ""), enabled: !!envId, select: selectTrue }).data;
  useEffect(() => {
    if (!c || !envId) return;
    return c.subscribe([`env.${envId}.metrics`, `env.${envId}.wires`]);
  }, [c, envId]);
  useEffect(() => {
    if (!c || !envId || !loaded) return;
    return c.subscribe(`env.${envId}`, qc.getQueryData<EnvironmentView>(qk.env(envId))?.seq);
  }, [c, qc, envId, loaded]);
  // Sparkline history: on first view and after every reconnect, fill what the
  // socket didn't deliver (the window before we arrived, the gap while offline).
  const status = useLiveStatus();
  useEffect(() => {
    if (!envId || !loaded || status !== "open") return;
    const ids = (qc.getQueryData<EnvironmentView>(qk.env(envId))?.resources ?? []).filter((r) => r.kind !== "volume" && r.status).map((r) => r.id);
    let live = true;
    const t = setTimeout(() => void backfillMetrics(ids, () => live), getSetting("ui.live.backfill_delay"));
    return () => {
      live = false;
      clearTimeout(t);
    };
  }, [qc, envId, loaded, status]);
}

/** Smallest server range that covers the sparkline window. */
const backfillRange = (windowMs: number) => (windowMs <= 5 * 60_000 ? "5m" : windowMs <= 15 * 60_000 ? "15m" : "1h");

async function backfillMetrics(ids: ID[], live: () => boolean) {
  const range = backfillRange(getSetting("ui.canvas.sparkline_window"));
  await Promise.all(
    ids.map(async (id) => {
      const s = await api.metrics(id, range).catch(() => null);
      if (!s?.t.length || !live()) return;
      // Spacing of the history points: a live sample closer than that already covers one.
      const tol = s.t.length > 1 ? (s.t.at(-1)! - s.t[0]!) / (s.t.length - 1) : 1000;
      // Functions: runs per step become per second, like the live samples.
      const perSec = (v?: number[]) => v?.map((n) => (n * 1000) / tol);
      metricsStore.fill(id, { t: s.t, netIn: s.rx, netOut: s.tx, mem: s.mem, swap: s.swap, gpu: s.gpu, gpuMem: s.gpuMemory, cpu: s.cpu, req: perSec(s.requests), inv: perSec(s.invocations) }, tol);
    }),
  );
}

const selectTrue = () => true;
