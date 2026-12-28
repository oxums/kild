// The machine's context menus: its card and panel header, and a snapshot's
// row. Fastest first (the console, then power), copying and the tabs next,
// Force off last and apart from Stop. The canvas adds its standard rows
// (rename, icon, colour, group, delete) after these. A system's tile has its
// own beside it (SystemPicker.tsx).
import { ArchiveRestore, Copy, Trash2 } from "lucide-react";
import { actionItem } from "@/actions/registry";
import { backupMenu } from "@/backups/menus";
import { copyText, resourceOf } from "@/canvas/ops";
import type { MenuEntry } from "@/ui/menu-types";
// oxlint-disable-next-line import/no-unassigned-import -- registers the machine actions
import "./actions";
import type { VmSnapshotView } from "./api";
import { machineOf } from "./logic";
import { deleteSnapshot, restoreSnapshot } from "./ops";
import { vmOf } from "./queries";
import { pendingOf } from "./store";

const sep: MenuEntry = { kind: "separator" };

export function vmMenu(envId: string, id: string): MenuEntry[] {
  const t = { targets: [id], envId };
  const m = machineOf(resourceOf(envId, id)?.status, vmOf(id), pendingOf(id));
  return [
    actionItem("vm.console", t),
    actionItem("vm.display", t),
    sep,
    // One place for the power button: it does what the machine isn't doing.
    actionItem(m.on || m.state === "unknown" ? "vm.stop" : "vm.start", t),
    actionItem("vm.restart", t),
    actionItem("vm.snapshot", t),
    sep,
    {
      kind: "submenu",
      label: "Copy",
      icon: Copy,
      items: [actionItem("vm.copyAddress", t, "Address"), actionItem("vm.copySsh", t, "SSH command"), actionItem("vm.copyConsole", t, "Console command"), sep, actionItem("service.copyHost", t, "Internal hostname"), actionItem("service.copyId", t, "Id")],
    },
    actionItem("vm.snapshots", t),
    actionItem("service.deployments", t),
    actionItem("service.metrics", t),
    actionItem("service.settings", t),
    ...backupMenu(envId, id),
    sep,
    actionItem("vm.forceOff", t),
  ];
}

/** `wait`: why nothing can be done to it now, or false. */
export function snapshotMenu(envId: string, id: string, s: VmSnapshotView, wait: string | false): MenuEntry[] {
  return [
    { kind: "item", label: "Restore…", icon: ArchiveRestore, disabled: wait, onSelect: () => void restoreSnapshot(envId, id, s) },
    { kind: "item", label: "Copy name", icon: Copy, onSelect: () => copyText(s.name, "snapshot name") },
    sep,
    { kind: "item", label: "Delete…", icon: Trash2, danger: true, disabled: wait, onSelect: () => void deleteSnapshot(envId, id, s) },
  ];
}
