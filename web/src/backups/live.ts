// Live events → backup caches, patched in place (setQueryData), never a
// refetch storm. Kinds (core/store/sqlite/backups.go, core/dr/service.go):
//   env.<id>   backup.created|updated (Backup), backup.deleted ({id}), restore.created|updated (Restore,
//              on the target env), backup_policy.updated (id = resource; the stored policy or
//              {inherited: true}, not the Policy view, so it refetches)
//   instance   backup_destination.created|updated (the destination without usage), .deleted ({id}),
//              instance_export.queued|started|progress|succeeded|failed (ExportView), .deleted
import { useQueryClient, type QueryClient } from "@tanstack/react-query";
import type { Event } from "@/gen/kild/live/v1/live_pb";
import { parseJsonBytes } from "@/live/frames";
import { useTopic } from "@/live/LiveProvider";
import { bk, dropBackup, putBackup, putExport, putRestore, upsertById } from "./queries";
import type { Backup, BackupDestination, InstanceExport, Restore } from "./types";

const json = <T>(ev: Event): T | undefined => (ev.payload.case === "json" ? parseJsonBytes<T>(ev.payload.value) : undefined);

/** Applies one event to the caches. Returns whether it was a backup event. */
export function applyBackupEvent(qc: QueryClient, ev: Event): boolean {
  const envId = ev.topic.startsWith("env.") ? ev.topic.split(".")[1]! : "";
  switch (ev.kind) {
    case "backup.created":
    case "backup.updated": {
      const b = json<Backup>(ev);
      if (b) putBackup(qc, b);
      return true;
    }
    case "backup.deleted":
      dropBackup(qc, ev.id, envId || undefined);
      return true;
    case "restore.created":
    case "restore.updated": {
      const r = json<Restore>(ev);
      if (r) putRestore(qc, r);
      return true;
    }
    case "backup_policy.updated":
      if (envId) {
        void qc.invalidateQueries({ queryKey: bk.policy(envId, ev.id) });
        void qc.invalidateQueries({ queryKey: bk.policies(envId) });
      }
      return true;
    case "backup_destination.created":
    case "backup_destination.updated": {
      const d = json<Omit<BackupDestination, "usage">>(ev);
      if (!d) return true;
      // The event carries no usage: keep the cached one. A new default unsets the old one on the server; mirror it.
      qc.setQueryData<BackupDestination[]>(bk.destinations, (l) => {
        const usage = l?.find((x) => x.id === d.id)?.usage ?? { bytes: 0, count: 0 };
        return upsertById(d.isDefault ? l?.map((x) => ({ ...x, isDefault: false })) : l, { ...d, usage }, false);
      });
      return true;
    }
    case "backup_destination.deleted":
      qc.setQueryData<BackupDestination[]>(bk.destinations, (l) => l?.filter((x) => x.id !== ev.id));
      return true;
    case "instance_export.queued":
    case "instance_export.started":
    case "instance_export.progress":
    case "instance_export.succeeded":
    case "instance_export.failed": {
      const e = json<InstanceExport>(ev);
      if (e) putExport(qc, e);
      return true;
    }
    case "instance_export.deleted":
      qc.setQueryData<InstanceExport[]>(bk.exports, (l) => l?.filter((x) => x.id !== ev.id));
      return true;
  }
  return false;
}

/** Keeps the backup caches of an environment (and the instance's destinations and exports) live while mounted. */
export function useBackupsLive(envId: string | undefined) {
  const qc = useQueryClient();
  const on = (ev: Event) => void applyBackupEvent(qc, ev);
  useTopic(envId ? `env.${envId}` : null, on);
  useTopic("instance", on);
}
