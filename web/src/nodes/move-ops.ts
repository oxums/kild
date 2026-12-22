// What people do to a volume on a node (D356) outside the move sheet: the menu
// entries, and the actions the sheet and the volume's panel share.
import { Server, Undo2 } from "lucide-react";
import type { EnvironmentView } from "@/api/types";
import { qk } from "@/api/queries";
import { queryClient } from "@/app/queryClient";
import { subjectOf } from "@/backups/logic";
import { bk } from "@/backups/queries";
import { openRestore } from "@/backups/store";
import { ago } from "@/lib/format";
import { confirm } from "@/ui/confirm";
import type { MenuEntry } from "@/ui/menu-types";
import { toast } from "@/ui/toast";
import { errText } from "@/traces/http";
import { clock } from "./logic";
import { closeMove, openMove } from "./move-store";
import { placementApi, type MovePlan, type VolumeCopy } from "./placement-api";
import { volumeNames } from "./placement-logic";
import { cachedPlace, readPlacement } from "./placement-queries";

/** For a volume's menu, or a service's with its volumes. Empty with one machine, and for a service without data: its replicas are placed anew by themselves. */
export function moveMenu(envId: string, volumeIds: readonly string[]): MenuEntry[] {
  const v = cachedPlace(envId, volumeIds);
  if (!v) return [];
  const show = (to?: string) => () => openMove(envId, v.id, to);
  if (v.move) return [{ kind: "item", label: `Show the move to ${v.move.toName}`, icon: Server, onSelect: show() }];
  if (v.state === "unreachable") return [{ kind: "item", label: `${v.nodeName} does not answer…`, icon: Server, onSelect: show() }];
  const back = v.kept.filter((k) => k.node !== v.node).at(-1);
  return [
    { kind: "item", label: "Move to another node…", icon: Server, onSelect: show() },
    ...(back ? [{ kind: "item" as const, label: `Move back to ${back.nodeName}…`, icon: Undo2, onSelect: show(back.node) }] : []),
  ];
}

/** Deletes the copy an earlier move left behind. */
export async function deleteCopy(envId: string, volumeId: string, name: string, c: VolumeCopy) {
  const ok = await confirm({
    title: `Delete the old copy on ${c.nodeName}?`,
    body: `It is ${name} as it was at ${clock(c.at, Date.now())}. What runs now does not use it.${c.until ? "" : " It was left on a node that was lost, so it may hold data that nothing else has."} This cannot be undone.`,
    confirmLabel: "Delete the copy",
    danger: true,
  });
  if (!ok) return;
  await toast.promise(placementApi.deleteCopy(envId, volumeId, c.node), { loading: `Deleting the copy on ${c.nodeName}`, success: `The old copy on ${c.nodeName} is deleted`, error: (e) => ({ title: "The copy was not deleted", description: errText(e) }) }).catch(() => {});
  await readPlacement();
}

/** Starts a restore whose new volume is on that machine, and opens it: swapping it in is the restore's own last step. */
export async function restoreElsewhere(envId: string, p: MovePlan, to: { node: string; name: string }) {
  const b = p.backup;
  if (!b) return;
  const what = p.service || volumeNames(p);
  const ok = await confirm({
    title: `Restore ${what} from its backup on ${to.name}?`,
    body: `The newest backup is from ${clock(b.at, Date.now())} (${ago(b.at)}). What was written after that is not in it. The data on ${p.fromName} is not touched. You look at the restored data first, and swap it in when it is right.`,
    confirmLabel: "Restore there",
  });
  if (!ok) return;
  const { restore } = await placementApi.move(envId, p.volumeId, { to: to.node, data: "backup", backupId: b.id }, "true");
  if (!restore) return;
  void queryClient.invalidateQueries({ queryKey: bk.restores(envId) });
  closeMove();
  openRestore(envId, subjectOf(queryClient.getQueryData<EnvironmentView>(qk.env(envId)), p.volumeId), restore.backupId, restore.id);
}
