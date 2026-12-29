// The entries of a group in context menus: the database's node, the menu of the
// Availability section, a member's row and a part's node. All of them run the
// actions of ./actions.ts.
import { Copy, FileText, ShieldCheck } from "lucide-react";
import { actionItem } from "@/actions/registry";
import { qk } from "@/api/queries";
import type { EnvironmentView, Resource } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { mentionItem, resourceMention } from "@/assistant/mention-menu";
import { cardIconsMenu } from "@/canvas/card-icons";
import { copyText } from "@/panel/CopyButton";
import { openDeployment } from "@/panel/panel-store";
import { refreshContextMenu } from "@/ui/context-menu";
import type { MenuEntry } from "@/ui/menu-types";
import { cannotPromote, type HaMember, type HaState } from "./ha-logic";
import { cachedHa, freshenHa } from "./ha-ops";
import { groupOf, isGroup } from "./parts";

const sep: MenuEntry = { kind: "separator" };

/** What a person can do with a group, in the section's own menu and as a submenu of the node. */
export function groupMenu(envId: string, id: string, s = cachedHa(id)): MenuEntry[] {
  const t = { targets: [id], envId };
  return [
    actionItem("data.switchover", t, "Switch over…"),
    ...(cannotPromote(s) ? [] : [actionItem("data.promote", t, "Promote…")]),
    actionItem("data.ha_convert", t, "Arrange again…"),
    sep,
    actionItem("data.copy_write", t),
    actionItem("data.copy_read", t),
    sep,
    actionItem("data.ha_revert", t),
  ];
}

/** The database's node: one entry while it is single, and its group as a submenu. */
export function availabilityMenu(envId: string, r: Resource): MenuEntry[] {
  const t = { targets: [r.id], envId };
  if (!isGroup(r)) return [actionItem("data.availability", t, "Availability"), actionItem("data.ha_convert", t, "Make highly available…")];
  void freshenHa(r.id)?.then(refreshContextMenu);
  return [
    ...(cannotPromote(cachedHa(r.id)) ? [] : [actionItem("data.promote", t, "Promote…")]),
    { kind: "submenu", label: "Availability", icon: ShieldCheck, items: [actionItem("data.availability", t, "Show availability"), sep, ...groupMenu(envId, r.id)] },
  ];
}

/** What it writes now, over whatever page is open. */
function logsItem(envId: string, id: string): MenuEntry {
  const deployment = queryClient.getQueryData<EnvironmentView>(qk.env(envId))?.resources.find((r) => r.id === id)?.status?.deploymentId;
  return {
    kind: "item",
    label: "Logs",
    icon: FileText,
    disabled: deployment ? false : "It has no deployment yet",
    onSelect: () => openDeployment(id, deployment!, "runtime"),
  };
}

/** A member in the section. */
export function memberMenu(envId: string, dbId: string, m: HaMember, s: HaState): MenuEntry[] {
  const t = { targets: [dbId], envId, subject: { to: m.id } };
  const promote = !cannotPromote(s);
  return [
    promote ? actionItem("data.promote", t, "Promote this one…") : actionItem("data.switchover", t, "Switch over to this one…"),
    sep,
    logsItem(envId, m.id),
    actionItem("service.metrics", { targets: [m.id], envId }, "Metrics"),
    actionItem("service.open", { targets: [m.id], envId }, "Open its page"),
    sep,
    mentionItem(resourceMention(envId, m.id, m.name)),
    { kind: "item", label: "Copy name", icon: Copy, onSelect: () => void copyText(m.name, "the name") },
  ];
}

/** A part's own node, shown with "Show parts of groups": what the server refuses is not offered. */
export function partMenu(envId: string, r: Resource): MenuEntry[] {
  const db = groupOf(r);
  void freshenHa(db)?.then(refreshContextMenu);
  const t = { targets: [r.id], envId };
  return [
    actionItem("service.open", t),
    actionItem("data.availability", t, "Availability of its group"),
    ...(r.ha?.part === "member" ? [cannotPromote(cachedHa(db)) ? actionItem("data.switchover", t, "Switch over to this one…") : actionItem("data.promote", t, "Promote this one…")] : []),
    sep,
    logsItem(envId, r.id),
    actionItem("service.metrics", t),
    sep,
    mentionItem(resourceMention(envId, r.id, r.name)),
    actionItem("service.rename", t),
    cardIconsMenu(r.id),
    actionItem("service.copyHost", t, "Copy internal hostname"),
    actionItem("service.copyId", t, "Copy id"),
    sep,
    actionItem("service.redeploy", t),
    actionItem("service.restart", t),
  ];
}
