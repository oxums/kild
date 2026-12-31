// What a click does with points and runs, and the menus that carry it.
import { Anchor, CalendarClock, Camera, Clock3, CopyPlus, Pencil, Pin, RotateCcw, Trash2 } from "lucide-react";
import { envQuery } from "@/api/queries";
import { queryClient } from "@/app/queryClient";
import { router } from "@/app/router";
import { hereMention, mentionItem, resourceMention } from "@/assistant/mention-menu";
import { problemOf } from "@/backups/logic";
import { rfc3339, shortStamp } from "@/backups/pitr/time";
import { localZone } from "@/gates/time";
import { serverNow } from "@/live/client";
import { applyStaged, copy, stage } from "@/panel/ops";
import { confirm } from "@/ui/confirm";
import { confirmDeletes } from "@/ui/confirm-deletes";
import type { MenuEntry } from "@/ui/menu-types";
import { toast } from "@/ui/toast";
import { setLifeUi } from "../life/store";
import { openReview } from "../review";
import { travelApi, type Point, type Row, type Run } from "./api";
import { lacks, names, pointName, type Denied } from "./logic";
import { dropPoint, putPoint, putRun, tk } from "./queries";

/** What happened, why and how to fix it, in the corner. */
export function tell(e: unknown) {
  const p = problemOf(e);
  toast({ title: p.what, description: [p.why, p.fix].filter(Boolean).join(" "), tone: "danger" });
}

const when = (p: Point) => shortStamp(Date.parse(p.at), localZone(), serverNow());

/** It stays until somebody deletes it, whatever the schedule keeps. */
export async function takePoint(envId: string) {
  try {
    const p = await travelApi.take(envId, { keep: true });
    putPoint(queryClient, p);
    const less = lacks(p);
    toast({
      title: less ? "The point is not complete" : "Point taken",
      description: less || undefined,
      tone: less ? "info" : "success",
      action: { label: "Show", onClick: () => setLifeUi({ history: { envId, at: Date.parse(p.at), point: p.id } }) },
    });
  } catch (e) {
    tell(e);
  }
}

/** One every hour from now on. The server takes the first at once. */
export async function takeHourly(envId: string) {
  try {
    queryClient.setQueryData(tk.state(envId), await travelApi.set(envId, { schedule: "hourly" }));
  } catch (e) {
    tell(e);
  }
}

/** Shown at once, and put back when the server refuses, or somebody after the question: a point that the schedule has no room for goes as soon as nobody keeps it. */
async function change(p: Point, patch: { name?: string; keep?: boolean }) {
  putPoint(queryClient, { ...p, name: patch.name ?? p.name, kept: patch.keep ?? p.kept });
  try {
    const now = await confirmDeletes((yes) => travelApi.update(p.environmentId, p.id, { ...patch, ...(yes && { confirmDelete: true }) }), { about: `${pointName(p)}, ${when(p)}.`, title: "Stop keeping this point?", confirmLabel: "Stop keeping it" });
    putPoint(queryClient, now ?? p);
    return !!now;
  } catch (e) {
    putPoint(queryClient, p);
    tell(e);
    return false;
  }
}

export const namePoint = (p: Point, name: string) => change(p, { name });
export const keepPoint = (p: Point) => change(p, { keep: !p.kept });

async function deletePoint(p: Point) {
  const ok = await confirm({ title: "Delete this point?", body: `${pointName(p)}, ${when(p)}. Its data goes with it, for good.`, confirmLabel: "Delete point", danger: true });
  if (!ok) return;
  try {
    await travelApi.remove(p.environmentId, p.id);
    dropPoint(queryClient, p.environmentId, p.id);
  } catch (e) {
    tell(e);
  }
}

/**
 * Leaves resources out of going back (config.timeTravel), or not any more. The server applies that
 * at once. Where it does not (envs.changes.instant_apply is off, or the environment is protected),
 * it is applied here when nothing else is in the draft, and waits there with the rest otherwise.
 */
export async function leaveAsIs(envId: string, rows: Pick<Row, "resourceId" | "name">[], leave = true) {
  try {
    // Read now: what somebody changed or staged a moment ago must not be undone, or applied, with this.
    const env = await queryClient.fetchQuery({ ...envQuery(envId), staleTime: 0 });
    const waits: string[] = [];
    let alone = !env.changeset;
    for (const { resourceId: id, name } of rows) {
      const r = env.resources.find((x) => x.id === id);
      if (!r) continue;
      const draft = await stage(envId, id, { config: { ...r.config, timeTravel: leave ? "stays" : "auto" } }, "setting");
      if (draft?.changes.some((c) => c.resourceId === id && c.path === "config.timeTravel")) waits.push(name);
      alone &&= draft?.changes.length === waits.length; // and nobody staged something in between
      if (!draft) break; // it said why
    }
    if (!waits.length) return;
    const text = `${names(waits)} ${leave ? (waits.length > 1 ? "stay as they are" : "stays as it is") : waits.length > 1 ? "go back too" : "goes back too"}`;
    if (!alone) return void toast({ title: `Staged: ${text}`, description: "It counts once your draft is applied.", action: { label: "Review", onClick: () => openReview(envId) } });
    await applyStaged(envId, { deploy: false, message: `${text} when the environment goes back` });
  } catch (e) {
    tell(e);
  }
}

/** Sends something to a run and shows its answer at once; false when it was refused. */
export async function act(send: Promise<Run>): Promise<boolean> {
  try {
    putRun(queryClient, await send);
    return true;
  } catch (e) {
    tell(e);
    return false;
  }
}

/** Asks first once something was copied: that may have taken an hour. track: shows that the server is busy with it (ui/button.tsx useBusy). */
export async function stopRun(r: Run, track = (p: Promise<unknown>) => p) {
  const made = r.items.filter((i) => i.state === "ready").length;
  const lose = made ? `${made === r.items.length ? "Every copy is ready" : `${made} of ${r.items.length} copies are ready`}, and they are deleted.` : "What was copied so far is deleted.";
  if (r.items.some((i) => i.state !== "waiting") && !(await confirm({ title: r.mode === "copy" ? "Stop making the copy?" : "Stop going back?", body: `${lose} Nothing that runs was touched.`, confirmLabel: "Stop", danger: true }))) return;
  await track(act(travelApi.abort(r.id)));
}
export const openCopy = (r: Run) => void router.navigate({ to: "/p/$projectId/e/$envId", params: { projectId: r.projectId, envId: r.intoEnvironmentId } });
/** Why a service did not start. */
export const openLogs = (r: Run, resourceId: string, deploymentId: string) =>
  void router.navigate({ to: "/p/$projectId/e/$envId", params: { projectId: r.projectId, envId: r.intoEnvironmentId }, search: { sel: resourceId, tab: "deployments", dep: `${deploymentId}:runtime` } });

/** A moment to look at, and what to ask once its plan is there. */
export type Go = (m: { at: number; point?: string }, then?: "copy" | "back") => void;

/** The menu of a moment, on the band and in the list of points. */
export function momentMenu(envId: string, at: number | null, point: Point | undefined, no: Denied, f: { go: Go; name(p: Point): void; schedule(): void }): MenuEntry[] {
  const none = at === null ? "Choose a moment first" : false;
  const locked = no.edit || (point?.state === "taking" && "It is still being taken");
  const m = { at: at ?? 0, point: point?.id };
  return [
    { kind: "item", label: "Open as a copy…", icon: CopyPlus, disabled: none || no.copy, onSelect: () => f.go(m, "copy") },
    { kind: "item", label: "Go back here…", icon: RotateCcw, disabled: none || no.back, onSelect: () => f.go(m, "back") },
    { kind: "separator" },
    ...(point
      ? ([
          { kind: "item", label: "Keep", icon: Pin, checked: point.kept, disabled: locked, onSelect: () => void keepPoint(point) },
          { kind: "item", label: "Name…", icon: Pencil, disabled: locked, onSelect: () => f.name(point) },
          { kind: "item", label: "Delete…", icon: Trash2, danger: true, disabled: locked, onSelect: () => void deletePoint(point) },
          { kind: "separator" },
        ] satisfies MenuEntry[])
      : []),
    { kind: "item", label: "Take a point now", icon: Camera, disabled: no.take, onSelect: () => void takePoint(envId) },
    { kind: "item", label: "Schedule…", icon: CalendarClock, onSelect: f.schedule },
    { kind: "item", label: "Copy the time", icon: Clock3, disabled: none, onSelect: () => void copy(rfc3339(m.at, localZone()), "the time") },
    mentionItem(hereMention(envId)),
  ];
}

/** The menu of something in the plan that is there today. marked: it was left as it is. */
export const rowMenu = (envId: string, r: Row, no: Denied["edit"], marked: boolean): MenuEntry[] => [
  ...(!marked
    ? [{ kind: "item" as const, label: "Leave it as it is", icon: Anchor, disabled: no, onSelect: () => void leaveAsIs(envId, [r]) }]
    : ["bucket", "queue", "vm"].includes(r.kind) // those never can
      ? []
      : [{ kind: "item" as const, label: "Let it go back too", icon: Clock3, disabled: no, onSelect: () => void leaveAsIs(envId, [r], false) }]),
  mentionItem(resourceMention(envId, r.resourceId, r.name, r.kind)),
];
