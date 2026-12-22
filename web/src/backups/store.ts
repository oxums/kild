// What the backups host shows: the per-resource sheet, the restore wizard, a
// run's log, the Review sheet after a swap. Outside React so actions, menus
// and palette entries open them from anywhere.
import { useSyncExternalStore } from "react";
import type { Moment, Subject } from "./logic";
import { baseMoment } from "./pitr/logic";
import type { Backup } from "./types";

export type SheetTab = "timeline" | "policy" | "restores";

export interface BackupsUi {
  /** The backups sheet, for a subject (or a picker when envId only). */
  sheet: { envId: string; subject?: Subject; tab: SheetTab; focus?: string } | null;
  /** The restore wizard: from a backup, to a moment, or for a subject. */
  restore: { envId: string; subject?: Subject; backupId?: string; moment?: Moment; restoreId?: string; seq: number } | null;
  logs: { backupId: string; name: string } | null;
  review: string | null;
}

let opened = 0;
let ui: BackupsUi = { sheet: null, restore: null, logs: null, review: null };
const subs = new Set<() => void>();

export function setBackupsUi(patch: Partial<BackupsUi>) {
  ui = { ...ui, ...patch };
  subs.forEach((f) => f());
}

export const getBackupsUi = () => ui;

export function useBackupsUi(): BackupsUi {
  return useSyncExternalStore(
    (f) => {
      subs.add(f);
      return () => subs.delete(f);
    },
    () => ui,
  );
}

export const openBackups = (envId: string, subject?: Subject, tab: SheetTab = "timeline", focus?: string) => setBackupsUi({ sheet: { envId, subject, tab, focus } });
export const openRestore = (envId: string, subject?: Subject, backupId?: string, restoreId?: string) => setBackupsUi({ restore: { envId, subject, backupId, restoreId, seq: ++opened } });
/** Point-in-time recovery: the wizard with the moment filled in. */
export const openRestoreAt = (envId: string, subject: Subject, moment: Moment) => setBackupsUi({ restore: { envId, subject, moment, seq: ++opened } });
/** Restore from a row: a base backup is no dump, it goes to the moment it ended. */
export function openRestoreOf(b: Backup, subject?: Subject) {
  const m = baseMoment(b);
  return m && subject ? openRestoreAt(b.environmentId, subject, m) : openRestore(b.environmentId, subject, b.id);
}
export const openRunLogs = (backupId: string, name: string) => setBackupsUi({ logs: { backupId, name } });
