// Context menus for backup surfaces (D32): backup rows, destinations,
// exports, and the backup entries the canvas menus add to volume tabs and
// database nodes. Every entry is also a button somewhere.
import { ArchiveRestore, Copy, Download, FileText, Fingerprint, HardDriveDownload, Pencil, ShieldCheck, Star, StarOff, Trash2, Wifi, CheckCircle2, Terminal } from "lucide-react";
import { actionItem } from "@/actions/registry";
import { queryClient } from "@/app/queryClient";
import { qk } from "@/api/queries";
import type { EnvironmentView } from "@/api/types";
import type { MenuEntry } from "@/ui/menu-types";
import { subjectOf, testRunning } from "./logic";
import * as ops from "./ops";
import { openRestoreOf, openRunLogs } from "./store";
import type { Backup, BackupDestination, InstanceExport } from "./types";

const sep: MenuEntry = { kind: "separator" };

/** Back up now, Backups…, Restore… for a canvas id (volume tab or database node); empty for anything else. */
export function backupMenu(envId: string, id: string): MenuEntry[] {
  const s = subjectOf(queryClient.getQueryData<EnvironmentView>(qk.env(envId)), id);
  if (!s || (s.kind !== "database" && s.kind !== "volume" && s.kind !== "vm" && !s.viaVolume)) return [];
  const t = { targets: [id], envId };
  return [sep, actionItem("backup.now", t, "Back up now"), actionItem("backup.open", t, "Backups…"), actionItem("backup.restore", t, "Restore…")];
}

export function backupRowMenu(b: Backup): MenuEntry[] {
  const done = b.state === "succeeded";
  const why = b.state === "failed" ? "This backup failed: it holds no data" : "Still running";
  return [
    {
      kind: "item",
      label: "Restore…",
      icon: ArchiveRestore,
      disabled: done ? false : why,
      onSelect: () => {
        const s = subjectOf(queryClient.getQueryData<EnvironmentView>(qk.env(b.environmentId)), b.resourceId);
        openRestoreOf(b, s);
      },
    },
    { kind: "item", label: "Download", icon: Download, disabled: done ? false : why, onSelect: () => void ops.downloadBackup(b) },
    { kind: "item", label: "Verify now", icon: ShieldCheck, disabled: done ? (testRunning(b.restoreTest) ? "A restore test is running" : false) : why, onSelect: () => void ops.verifyBackup(b) },
    { kind: "item", label: b.pinned ? "Unpin" : "Pin (keep forever)", icon: b.pinned ? StarOff : Star, disabled: b.id.startsWith("tmp_") ? "Starting…" : false, onSelect: () => void ops.pinBackup(b) },
    sep,
    { kind: "item", label: "View logs", icon: FileText, disabled: b.id.startsWith("tmp_") ? "Starting…" : false, onSelect: () => openRunLogs(b.id, `${b.resourceName} backup`) },
    { kind: "item", label: "Copy id", icon: Fingerprint, onSelect: () => void ops.copy(b.id, "backup id") },
    { kind: "item", label: "Copy sha256", icon: Copy, disabled: b.sha256 ? false : "No checksum yet", onSelect: () => void ops.copy(b.sha256, "sha256") },
    sep,
    { kind: "item", label: "Delete…", icon: Trash2, danger: true, disabled: b.pinned ? "Pinned: unpin it first" : b.state === "running" || b.state === "queued" ? "Still running" : false, onSelect: () => void ops.deleteBackup(b) },
  ];
}

export function destinationMenu(d: BackupDestination, h: { test(): void; edit(): void }): MenuEntry[] {
  return [
    { kind: "item", label: "Test", icon: Wifi, onSelect: h.test },
    { kind: "item", label: "Make default", icon: CheckCircle2, disabled: d.isDefault ? "Already the default" : false, onSelect: () => void ops.makeDefault(d) },
    { kind: "item", label: "Edit…", icon: Pencil, onSelect: h.edit },
    { kind: "item", label: "Copy id", icon: Fingerprint, onSelect: () => void ops.copy(d.id, "destination id") },
    sep,
    { kind: "item", label: "Delete…", icon: Trash2, danger: true, onSelect: () => void ops.deleteDestination(d) },
  ];
}

export function exportMenu(e: InstanceExport): MenuEntry[] {
  const done = e.state === "succeeded";
  return [
    { kind: "item", label: "Download", icon: HardDriveDownload, disabled: done ? false : e.state === "failed" ? "The export failed" : "Still running", onSelect: () => void ops.downloadExport(e) },
    { kind: "item", label: "Copy import command", icon: Terminal, disabled: done && e.importCommand ? false : "Not finished", onSelect: () => void ops.copy(e.importCommand ?? "", "import command") },
    { kind: "item", label: "Copy sha256", icon: Copy, disabled: e.sha256 ? false : "No checksum yet", onSelect: () => void ops.copy(e.sha256 ?? "", "sha256") },
    sep,
    { kind: "item", label: "Delete…", icon: Trash2, danger: true, disabled: e.state === "running" || e.state === "queued" ? "Still running" : false, onSelect: () => void ops.deleteExport(e) },
  ];
}
