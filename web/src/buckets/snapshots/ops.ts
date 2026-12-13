// Volume snapshot operations, shared by the volume panel's Snapshots section
// and the volume "Snapshot" menu item (the access agent calls takeSnapshot).
// Restore and clone are staged: the new volume lands in the draft and nothing
// changes until Deploy.
import { runAction } from "@/actions/registry";
import { qk } from "@/api/queries";
import { queryClient } from "@/app/queryClient";
import { canvasHandle } from "@/canvas/handle";
import * as canvasOps from "@/canvas/ops";
import { errorText } from "@/panel/ops";
import { confirm } from "@/ui/confirm";
import { toast } from "@/ui/toast";
import { buckets } from "../api";
import { bucketSetting } from "../config";
import { qkb } from "../queries";
import type { Snapshot } from "../types";

const volName = (envId: string, volumeId: string) => canvasOps.volumeOf(envId, volumeId)?.volume.name ?? "the volume";
const refresh = (envId: string, volumeId: string) => queryClient.invalidateQueries({ queryKey: qkb.snapshots(envId, volumeId) });

/** Ids taken in this tab: their rows animate in (rows loaded from the server don't). */
export const fresh = new Set<string>();

/** Takes a snapshot now (a dated name when none is given), with Undo. Says why and how to fix it when the driver can't. */
export async function takeSnapshot(envId: string, volumeId: string, name?: string): Promise<void> {
  const vol = volName(envId, volumeId);
  try {
    const cap = await queryClient.fetchQuery({ queryKey: qkb.snapshotCap(envId, volumeId), queryFn: () => buckets.snapshotCapability(envId, volumeId), staleTime: 60_000 });
    if (!cap.supported) {
      toast({ title: `${vol} can't take snapshots`, description: [cap.reason, cap.fix].filter(Boolean).join(" "), tone: "danger" });
      return;
    }
    const s = await buckets.takeSnapshot(envId, volumeId, { name: name?.trim() || undefined, reason: "manual" });
    fresh.add(s.id);
    await refresh(envId, volumeId);
    toast({
      title: "Snapshot taken",
      description: `${s.name} of ${vol}.`,
      tone: "success",
      duration: bucketSetting("ui.snapshots.undo_window"),
      undo: async () => {
        await buckets.deleteSnapshot(envId, volumeId, s.id);
        await refresh(envId, volumeId);
      },
    });
  } catch (e) {
    toast({ title: `Couldn't snapshot ${vol}`, description: errorText(e), tone: "danger" });
  }
}

/** Deletes a snapshot after the user types its name. */
export async function deleteSnapshot(envId: string, volumeId: string, s: Snapshot): Promise<void> {
  const ok = await confirm({
    title: `Delete snapshot ${s.name}?`,
    body: `${volName(envId, volumeId)} keeps its data; only this point in time goes, and it can't be restored afterwards. Volumes already restored or cloned from it are not affected.`,
    confirmLabel: "Delete snapshot",
    danger: true,
    typeToConfirm: s.name,
  });
  if (!ok) return;
  try {
    await buckets.deleteSnapshot(envId, volumeId, s.id);
    toast({ title: `Deleted snapshot ${s.name}`, tone: "success" });
  } catch (e) {
    toast({ title: `Couldn't delete ${s.name}`, description: errorText(e), tone: "danger" });
  }
  await refresh(envId, volumeId);
}

/** After a staged restore or clone: show the new volume and the staged-changes bar, and say nothing happened yet. */
async function staged(envId: string, newId: string, what: string) {
  await queryClient.invalidateQueries({ queryKey: qk.env(envId) });
  const name = canvasOps.resourceOf(envId, newId)?.name ?? canvasOps.volumeOf(envId, newId)?.volume.name ?? "a new volume";
  if (canvasHandle.get()?.envId === envId) canvasHandle.get()?.select([newId]);
  toast({
    title: `Staged: ${what} into ${name}`,
    description: "Nothing changes until you deploy.",
    tone: "success",
    action: { label: "Review", onClick: () => void runAction("canvas.review") },
  });
}

/** Stages a restore: into a new volume, or replacing the attached one (the service's mount moves to it). Resolves to an error message (shown in the dialog), or undefined. */
export async function restoreSnapshot(envId: string, volumeId: string, s: Snapshot, mode: "new" | "replace", name?: string): Promise<string | undefined> {
  try {
    const r = await buckets.restoreSnapshot(envId, volumeId, s.id, { mode, name: name?.trim() || undefined });
    await refresh(envId, volumeId);
    await staged(envId, r.volumeId, `restore of ${s.name}`);
  } catch (e) {
    return errorText(e);
  }
}

/** Stages a new, unattached volume with the snapshot's data. */
export async function cloneSnapshot(envId: string, volumeId: string, s: Snapshot, name?: string): Promise<void> {
  try {
    const r = await buckets.cloneSnapshot(envId, volumeId, s.id, { name: name?.trim() || undefined });
    await staged(envId, r.volumeId, `clone of ${s.name}`);
  } catch (e) {
    toast({ title: `Couldn't clone ${s.name}`, description: errorText(e), tone: "danger" });
  }
}
