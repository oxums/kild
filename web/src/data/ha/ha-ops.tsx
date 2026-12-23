// What the Availability section, its dialogs, the menus and the palette do, and
// the live state they share. An action that is refused opens the section and
// says why there, wherever it came from.
import { queryOptions, useQuery } from "@tanstack/react-query";
import { useEffect, useRef } from "react";
import { qk } from "@/api/queries";
import type { EnvironmentView } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { canvasHandle } from "@/canvas/handle";
import type { Event } from "@/gen/kild/live/v1/live_pb";
import { parseJsonBytes } from "@/live/frames";
import { useLiveStatus, useTopic } from "@/live/LiveProvider";
import { useSetting } from "@/settings/store";
import { confirm } from "@/ui/confirm";
import { dk } from "../queries";
import { openHa, setHaUi, setSection, type HaView } from "../store";
import { answerOf, cannotRevert, haApi, primaryOf, type Answer, type HaInput, type HaState } from "./ha-logic";

/** id: the database of the group, never one of its parts. */
export interface Target {
  envId: string;
  id: string;
}

const FRESH = 30_000;
export const haQuery = (id: string) => queryOptions({ queryKey: dk.ha(id), queryFn: () => haApi.state(id), staleTime: FRESH, retry: false });
export const cachedHa = (id: string) => queryClient.getQueryData<HaState>(dk.ha(id));

/** For menus, which nothing keeps live: reads the state again unless that was just done. Resolves once it is worth drawing the menu again. */
export function freshenHa(id: string): Promise<void> | null {
  const q = queryClient.getQueryState(dk.ha(id));
  if (q?.fetchStatus === "fetching" || Date.now() - Math.max(q?.dataUpdatedAt ?? 0, q?.errorUpdatedAt ?? 0) < FRESH) return null;
  return queryClient.prefetchQuery({ ...haQuery(id), staleTime: 0 });
}

const readAgain = (id: string) => queryClient.invalidateQueries({ queryKey: dk.ha(id), exact: true });

async function put(id: string, s: HaState) {
  await queryClient.cancelQueries({ queryKey: dk.ha(id), exact: true }); // one on its way could be older
  queryClient.setQueryData(dk.ha(id), s);
}

/** database.ha.updated carries the whole state. */
export function applyHaEvent(id: string, ev: Event) {
  if (ev.kind !== "database.ha.updated" || ev.id !== id || ev.payload.case !== "json") return;
  void put(id, parseJsonBytes<HaState>(ev.payload.value));
}

/** How available a database is, live while mounted. */
export function useHa({ envId, id }: Target, enabled = true) {
  const status = useLiveStatus();
  const every = useSetting("ui.backups.poll_interval");
  const was = useRef(status);
  useEffect(() => {
    // Events of the time without a socket may be lost.
    if (enabled && status === "open" && was.current !== "open" && was.current !== "connecting") void readAgain(id);
    was.current = status;
  }, [status, enabled, id]);
  useTopic(enabled ? `env.${envId}` : null, (ev) => applyHaEvent(id, ev));
  return useQuery({ ...haQuery(id), enabled, refetchInterval: (q) => (status !== "open" && q.state.data?.op ? every : false) });
}

export const nameOf = (t: Target) => queryClient.getQueryData<EnvironmentView>(qk.env(t.envId))?.resources.find((r) => r.id === t.id)?.name ?? "Postgres";

/** Opens the Availability section, with the server's answer on the way: what was cached may be old. */
export function showAvailability(t: Target) {
  setSection(t.id, "availability");
  void readAgain(t.id);
  canvasHandle.get()?.openResource(t.id, "data");
}

/** Opens the wizard or a dialog. */
export function startHa(t: Target, view: HaView, to?: string) {
  openHa(t.envId, t.id, view, to);
  void readAgain(t.id);
}

/** What the server says to it before anyone agreed: nothing changes. */
export async function ask(t: Target, input: HaInput): Promise<Answer> {
  try {
    await haApi.act(t.id, input);
  } catch (err) {
    return answerOf(err, cachedHa(t.id));
  }
  return { kind: "ready", says: "" };
}

/** Sends an action someone agreed to, and puts its answer in the cache. Throws what the server refuses. */
export async function act(t: Target, input: Omit<HaInput, "confirm">): Promise<void> {
  const name = nameOf(t);
  const send = (as: string) => haApi.act(t.id, { ...input, confirm: as });
  const { state } = await send(name).catch((err: unknown) => {
    const a = answerOf(err);
    // Renamed, and not deployed yet: the server goes by the name it has now.
    if (a.kind === "ready" && a.name && a.name !== name) return send(a.name);
    throw err;
  });
  if (state) await put(t.id, state);
}

/** Back to a single Postgres, after a typed confirmation that lists what goes. */
export async function goBackToSingle(t: Target) {
  const refused = (error: unknown) => {
    showAvailability(t);
    setHaUi({ problem: { id: t.id, error } });
  };
  setHaUi({ problem: null });
  try {
    const s = await haApi.state(t.id);
    await put(t.id, s);
    const no = cannotRevert(s);
    if (no) return refused({ code: "no_way_back", what: "It can't go back to a single Postgres now", why: `${no}.`, fix: s.op ? "Try again when it is over." : !s.group ? "There is nothing left to do." : s.primary ? "To go back all the same: kild config set pgha.revert.window 0, then try again." : "Wait until the group has a primary again, or promote a member." });
    const name = nameOf(t);
    const ok = await confirm({
      title: "Go back to a single Postgres?",
      body: (
        <div className="flex flex-col gap-2.5">
          <p>
            {name} stops for about ten seconds, then starts alone with the data of <b className="font-medium text-fg">{primaryOf(s)?.name}</b>. After that, no other machine can take over.
          </p>
          {!!s.revert?.volumes.length && (
            <div>
              <p>These are deleted, each with its volume:</p>
              <ul aria-label="What is deleted" className="mt-1.5 flex max-h-32 flex-wrap gap-1 overflow-y-auto">
                {s.revert.volumes.map((v) => (
                  <li key={v} className="max-w-full truncate rounded-[4px] bg-tint/[0.07] px-1.5 font-mono text-[11px] leading-5 text-fg">
                    {v}
                  </li>
                ))}
              </ul>
            </div>
          )}
        </div>
      ),
      confirmLabel: "Go back",
      danger: true,
      typeToConfirm: name,
    });
    if (ok) await act(t, { action: "revert" });
  } catch (err) {
    refused(err);
  }
}
