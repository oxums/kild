// What the switch, the band's menu and the palette do to a database's archive.
import { Copy, Crosshair } from "lucide-react";
import { actionItem } from "@/actions/registry";
import { ApiError } from "@/api/api";
import { queryClient } from "@/app/queryClient";
import { confirm } from "@/ui/confirm";
import { confirmDeletes } from "@/ui/confirm-deletes";
import type { MenuEntry } from "@/ui/menu-types";
import { toast } from "@/ui/toast";
import type { Moment, Subject } from "../logic";
import { copy, toastProblem } from "../ops";
import { putBackup, putRestore } from "../queries";
import { openBackups } from "../store";
import type { Restore } from "../types";
import { pitrApi, type PitrInput, type PitrStatus } from "./api";
import { pk } from "./queries";
import { lengthText, shortStamp } from "./time";

export const cachedPitr = (s: Subject) => queryClient.getQueryData<PitrStatus>(pk.status(s.envId, s.resourceId));

type Track = (request: Promise<unknown>) => unknown;

/** Turns the archive on or off, or changes it. False when the person said no; throws what the server refused. track gets each request, not the time a question is open. */
export async function savePitr(s: Subject, input: PitrInput, track?: Track): Promise<boolean> {
  const put = (b: PitrInput) =>
    confirmDeletes((yes) => {
      const p = pitrApi.put(s.envId, s.resourceId, yes ? { ...b, confirmDelete: true } : b);
      track?.(p);
      return p;
    });
  let v: PitrStatus | null;
  try {
    v = await put(input);
  } catch (err) {
    if (!(err instanceof ApiError && err.status === 428 && err.code === "confirmation_required")) throw err;
    if (!(await confirm({ title: err.message, body: err.detail, confirmLabel: "Turn on anyway" }))) return false;
    v = await put({ ...input, confirm: "yes" });
  }
  if (!v) return false;
  const now = v;
  // The answer to a change is not measured: keep the estimate that was.
  queryClient.setQueryData<PitrStatus>(pk.status(s.envId, s.resourceId), (old) => ({ ...now, estimate: now.estimate ?? old?.estimate ?? null }));
  void queryClient.invalidateQueries({ queryKey: pk.timeline(s.envId, s.resourceId) });
  return true;
}

export async function turnOff(s: Subject, tz: string, track?: Track): Promise<boolean> {
  const v = cachedPitr(s);
  const until = v?.coveredAt ? `Moments up to ${shortStamp(Date.parse(v.coveredAt), tz, Date.now())} can still be restored, each until it is older than ${lengthText(v.windowMs)}.` : "Nothing is archived yet, so nothing can be restored from it.";
  const ok = await confirm({
    title: `Turn off point-in-time recovery for ${s.name}?`,
    body: `What stays: ${until} What stops: new changes are no longer protected to the second, only by backups. Turning it on again starts a new archive, with a gap in between.`,
    confirmLabel: "Turn off",
    danger: true,
  });
  return ok && savePitr(s, { enabled: false }, track);
}

/** For menus and the palette, where there is no card to show a problem in. */
export const orToast = (p: Promise<unknown>, what: string) => p.catch((err) => toastProblem(err, what));

export async function takeBase(s: Subject) {
  try {
    const b = await pitrApi.base(s.envId, s.resourceId);
    putBackup(queryClient, b);
    toast({ id: `base-${s.resourceId}`, title: `Taking a base backup of ${s.name}`, description: "Restores to moments after it are faster.", action: { label: "Show", onClick: () => openBackups(s.envId, s, "timeline", b.id) } });
  } catch (err) {
    toastProblem(err, "Couldn't take a base backup");
  }
}

export async function startPreview(r: Restore) {
  try {
    putRestore(queryClient, await pitrApi.startPreview(r.id));
    await queryClient.resetQueries({ queryKey: ["database", r.id] });
  } catch (err) {
    toastProblem(err, "Couldn't start the copy");
  }
}

/** The band's menu, also behind its More button. m: the chosen moment, if it can be restored. */
export function bandMenu(s: Subject, m: Moment | null, onRestore: (m: Moment) => void, enabled: boolean): MenuEntry[] {
  const t = { targets: [s.resourceId], envId: s.envId };
  const none = m ? false : "Pick a moment that can be restored first";
  return [
    { kind: "item", label: "Restore to this moment…", icon: Crosshair, disabled: none, onSelect: () => m && onRestore(m) },
    { kind: "item", label: "Copy this time", icon: Copy, disabled: none, onSelect: () => m && void copy(m.targetTime, "time") },
    { kind: "separator" },
    actionItem("pitr.base", t, "Take a base backup now"),
    { kind: "separator" },
    enabled ? actionItem("pitr.off", t, "Turn off…") : actionItem("pitr.on", t, "Turn on"),
  ];
}
