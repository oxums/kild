// Backup operations shared by buttons, menus and palette actions: each one
// updates the caches at once (optimistic where safe), confirms what is
// dangerous, and reports failures as what / why / fix.
import { queryClient } from "@/app/queryClient";
import { bytes } from "@/lib/format";
import { confirm } from "@/ui/confirm";
import { toast } from "@/ui/toast";
import { backups } from "./api";
import { problemOf, type Subject } from "./logic";
import { bk, dropBackup, putBackup, putExport, putRestore } from "./queries";
import { openBackups } from "./store";
import type { Backup, BackupDestination, InstanceExport, Restore } from "./types";

/** A failure toast in what / why / fix form. */
export function toastProblem(err: unknown, what?: string) {
  const p = problemOf(err);
  toast({ title: what ?? p.what, description: [what ? p.what : "", p.why, p.fix].filter(Boolean).join(" "), tone: "danger", duration: 10_000 });
}

export async function copy(text: string, what: string) {
  try {
    await navigator.clipboard.writeText(text);
    toast({ title: `Copied ${what}`, description: text.length > 80 ? `${text.slice(0, 77)}…` : text, tone: "success", duration: 2000 });
  } catch {
    toast({ title: `Couldn't copy ${what}`, description: "The browser blocked clipboard access. Allow it for this site, or select the text and press Ctrl+C.", tone: "danger" });
  }
}

/** Starts a backup now. A queued row appears at once and is replaced by the server's. */
export async function backUpNow(s: Subject, note = ""): Promise<Backup | null> {
  const tempId = `tmp_${Date.now().toString(36)}`;
  const temp: Backup = {
    id: tempId,
    projectId: "",
    environmentId: s.envId,
    resourceId: s.resourceId,
    resourceName: s.name,
    method: s.kind === "database" ? "dump" : s.kind === "vm" ? ("machine" as Backup["method"]) : "archive",
    engine: s.engine ?? "",
    state: "queued",
    trigger: "manual",
    note,
    sizeBytes: 0,
    storedBytes: 0,
    destinationId: "",
    keyId: "",
    sha256: "",
    tiers: [],
    pinned: false,
    startedAt: null,
    finishedAt: null,
    durationMs: 0,
    error: null,
    restoreTest: null,
    createdAt: new Date().toISOString(),
    updatedAt: new Date().toISOString(),
  };
  putBackup(queryClient, temp);
  try {
    const b = await backups.createBackup({ environmentId: s.envId, resourceId: s.resourceId, note: note || undefined });
    putBackup(queryClient, b, tempId);
    toast({
      id: `backup-${s.resourceId}`,
      title: `Backing up ${s.name}`,
      description: s.viaVolume ? `Through ${s.name}'s database tools: a file copy of ${s.viaVolume.name} while it runs would be corrupt.` : "It shows at the top of its backups with live progress.",
      action: { label: "Show", onClick: () => openBackups(s.envId, s, "timeline", b.id) },
    });
    return b;
  } catch (err) {
    dropBackup(queryClient, tempId, s.envId);
    toastProblem(err, `Couldn't back up ${s.name}`);
    return null;
  }
}

export async function pinBackup(b: Backup, pinned = !b.pinned) {
  putBackup(queryClient, { ...b, pinned });
  try {
    putBackup(queryClient, await backups.pinBackup(b.id, pinned));
  } catch (err) {
    putBackup(queryClient, b);
    toastProblem(err, pinned ? "Couldn't pin the backup" : "Couldn't unpin the backup");
  }
}

export async function verifyBackup(b: Backup) {
  try {
    putBackup(queryClient, await backups.verifyBackup(b.id));
    toast({ title: "Restore test started", description: `Restoring ${b.resourceName}'s backup into a throwaway workload to check it starts.` });
  } catch (err) {
    toastProblem(err, "Couldn't start the restore test");
  }
}

export async function downloadBackup(b: Backup) {
  try {
    await backups.download(b.id);
  } catch (err) {
    toastProblem(err, "Couldn't download the backup");
  }
}

export async function deleteBackup(b: Backup) {
  if (b.pinned) {
    toast({ title: "This backup is pinned", description: "Pinned backups are kept until unpinned. Unpin it (the star), then delete it.", tone: "info" });
    return;
  }
  const ok = await confirm({
    title: `Delete this backup of ${b.resourceName}?`,
    body: `The ${bytes(b.storedBytes)} backup from ${new Date(b.createdAt).toLocaleString()} is removed from its destination for good. Retention would ${b.tiers.length ? "otherwise keep it" : "remove it anyway later"}.`,
    confirmLabel: "Delete backup",
    danger: true,
    typeToConfirm: b.resourceName,
  });
  if (!ok) return;
  dropBackup(queryClient, b.id, b.environmentId);
  try {
    await backups.deleteBackup(b.id, b.id.slice(-6)); // the API's confirm is the id's last 6 characters (backup.ShortID)
    toast({ title: "Backup deleted", tone: "success" });
  } catch (err) {
    putBackup(queryClient, b);
    toastProblem(err, "Couldn't delete the backup");
  }
}

// ---------------------------------------------------------------- restores

export async function swapRestore(r: Restore, typed: string): Promise<string | null> {
  try {
    const { restore, changesetId } = await backups.swapRestore(r.id, typed);
    putRestore(queryClient, restore);
    return changesetId || r.targetEnvironmentId;
  } catch (err) {
    toastProblem(err, "Couldn't swap the restore in");
    return null;
  }
}

export async function resumeRestore(r: Restore) {
  try {
    putRestore(queryClient, await backups.resumeRestore(r.id));
  } catch (err) {
    toastProblem(err, "Couldn't resume the restore");
  }
}

export async function abortRestore(r: Restore): Promise<boolean> {
  const looking = !!r.targetTime && r.state === "ready"; // a copy to look at: nothing is running any more
  const ok = await confirm({
    title: looking ? "Discard the restored copy?" : `Abort the restore into ${r.targetResourceName}?`,
    body: `The staged copy is thrown away. ${r.targetResourceName} keeps its current data${r.preRestoreBackupId ? ", and the backup taken before the restore stays in its list" : ""}.`,
    confirmLabel: looking ? "Discard copy" : "Abort restore",
    danger: true,
  });
  if (!ok) return false;
  try {
    putRestore(queryClient, await backups.abortRestore(r.id));
    return true;
  } catch (err) {
    toastProblem(err, looking ? "Couldn't discard the copy" : "Couldn't abort the restore");
    return false;
  }
}

// ---------------------------------------------------------------- destinations

export async function makeDefault(d: BackupDestination) {
  try {
    const next = await backups.updateDestination(d.id, { isDefault: true });
    queryClient.setQueryData<BackupDestination[]>(bk.destinations, (l) => l?.map((x) => (x.id === next.id ? next : { ...x, isDefault: false })));
    toast({ title: `${d.name} is the default destination`, description: "New backup policies send their backups there.", tone: "success" });
  } catch (err) {
    toastProblem(err, "Couldn't change the default destination");
  }
}

export async function deleteDestination(d: BackupDestination) {
  if (d.usage.count) {
    // The server refuses (409) so no backup becomes unrestorable by accident.
    toast({
      title: `${d.name} still holds ${d.usage.count} ${d.usage.count === 1 ? "backup" : "backups"}`,
      description: `Delete them first (${bytes(d.usage.bytes)}): open each resource's backups (the API lists them: GET /v1/backups?destinationId=${d.id}). Then remove the destination.`,
      tone: "info",
      duration: 10_000,
    });
    return;
  }
  const ok = await confirm({
    title: `Remove the destination ${d.name}?`,
    body: "Kild forgets it. Nothing is stored there.",
    confirmLabel: "Remove destination",
    danger: true,
  });
  if (!ok) return;
  try {
    await backups.deleteDestination(d.id, d.name);
    queryClient.setQueryData<BackupDestination[]>(bk.destinations, (l) => l?.filter((x) => x.id !== d.id));
    toast({ title: `Removed ${d.name}`, tone: "success" });
  } catch (err) {
    toastProblem(err, `Couldn't remove ${d.name}`);
  }
}

// ---------------------------------------------------------------- instance exports

export async function createExport(includeVolumes: boolean, includeConfigSecrets: boolean): Promise<InstanceExport | null> {
  try {
    const e = await backups.createExport({ includeVolumes, includeConfigSecrets });
    putExport(queryClient, e);
    return e;
  } catch (err) {
    toastProblem(err, "Couldn't start the export");
    return null;
  }
}

export async function downloadExport(e: InstanceExport) {
  try {
    await backups.downloadExport(e.id);
  } catch (err) {
    toastProblem(err, "Couldn't download the export");
  }
}

export async function deleteExport(e: InstanceExport) {
  const ok = await confirm({
    title: "Delete this export?",
    body: `${e.fileName} (${bytes(e.sizeBytes)}) is removed from the server. Copies you downloaded are not affected.`,
    confirmLabel: "Delete export",
    danger: true,
  });
  if (!ok) return;
  try {
    await backups.deleteExport(e.id);
    queryClient.setQueryData<InstanceExport[]>(bk.exports, (l) => l?.filter((x) => x.id !== e.id));
  } catch (err) {
    toastProblem(err, "Couldn't delete the export");
  }
}
