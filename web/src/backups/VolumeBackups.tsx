// The backups card in the volume panel: last good backup and next run at a
// glance, Back up now / Backups… / Restore…, and a badge while a restore into
// this volume (or its database) is in progress. A database's data volume is
// backed up through the database, and the card says so.
import { useQuery } from "@tanstack/react-query";
import { ArchiveRestore, DatabaseBackup, History } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { envQuery } from "@/api/queries";
import type { EnvironmentView } from "@/api/types";
import { ago } from "@/lib/format";
import { useSpring } from "@/lib/motion";
import { Button } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { SpinnerClassic } from "@/ui/spinners";
import { useBackupsLive } from "./live";
import { inFlight, restoreOpen, restoreProgress, subjectOf, until } from "./logic";
import { backupMenu } from "./menus";
import * as ops from "./ops";
import { useNow } from "./parts";
import { usePolicy, useRestores, useTimeline } from "./queries";
import { openBackups, openRestore } from "./store";

export function VolumeBackups({ envId, volumeId }: { envId: string; volumeId: string }) {
  const s = useQuery({ ...envQuery(envId), select: (v: EnvironmentView) => subjectOf(v, volumeId) }).data;
  useBackupsLive(envId);
  const p = usePolicy(envId, s?.resourceId ?? "").data;
  const t = useTimeline(envId, s?.resourceId ?? "").data;
  const restores = useRestores(envId).data;
  const spring = useSpring("bouncy");
  const now = useNow();
  const menu = useContextMenu(() => backupMenu(envId, volumeId).filter((e) => e.kind !== "separator"));
  if (!s) return null;
  const items = t?.pages.flatMap((x) => x.items) ?? [];
  const good = items.find((b) => b.state === "succeeded");
  const running = items.find(inFlight);
  const restoring = restores?.find((r) => r.targetResourceId === s.resourceId && restoreOpen(r));

  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the menu is a shortcut; every entry is also a button here
    <div onContextMenu={menu} className="flex flex-col gap-2.5 rounded-lg bg-surface p-3.5 shadow-[0_0_0_1px_var(--color-line)]">
      <div className="flex items-center gap-2">
        <History size={14} className="text-fg-subtle" aria-hidden />
        <span className="text-xs font-medium text-fg-muted">Backups</span>
        <AnimatePresence initial={false}>
          {restoring && (
            <motion.button
              key="restoring"
              type="button"
              initial={{ opacity: 0, scale: 0.85 }}
              animate={{ opacity: 1, scale: 1 }}
              exit={{ opacity: 0, scale: 0.85 }}
              transition={spring}
              onClick={() => openRestore(restoring.targetEnvironmentId, s, restoring.backupId, restoring.id)}
              className="k-ring flex h-5 items-center gap-1 rounded-full bg-building/15 px-2 text-2xs font-medium text-building"
            >
              {restoring.state === "ready" ? "Ready to swap" : <><SpinnerClassic size={10} /> Restoring {Math.round(restoreProgress(restoring) * 100)}%</>}
            </motion.button>
          )}
        </AnimatePresence>
        <span className="flex-1" />
        {/* Fixed-height line: data arriving never moves the buttons below. */}
        <span className="h-4 truncate font-mono text-2xs text-fg-subtle tabular">
          {running ? "backing up…" : t ? (good ? `last ${ago(good.createdAt)}` : "none yet") : ""}
          {p?.enabled && p.nextRunAt ? ` · next ${until(Date.parse(p.nextRunAt) - now)}` : p && !p.enabled ? " · schedule off" : ""}
        </span>
      </div>
      {s.viaVolume && <p className="-mt-1 text-2xs text-pretty text-fg-subtle">Backed up through {s.name}'s database tools: a file copy of a running database is corrupt.</p>}
      <div className="grid grid-cols-3 gap-2">
        <Button size="sm" variant="primary" icon={DatabaseBackup} onClick={() => ops.backUpNow(s)}>
          Back up now
        </Button>
        <Button size="sm" icon={History} onClick={() => openBackups(envId, s)}>
          Backups…
        </Button>
        <Button size="sm" icon={ArchiveRestore} onClick={() => openRestore(envId, s)}>
          Restore…
        </Button>
      </div>
    </div>
  );
}
