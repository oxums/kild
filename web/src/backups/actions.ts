// Backup actions (backup.*, restore.*, instance.export): one behaviour for the
// palette, the canvas menus (volume tab, database node) and buttons. Imported
// once by shell/actions.ts; keeps its imports light (the screens load lazily).
import { Archive, ArchiveRestore, DatabaseBackup, HardDriveDownload, History, ShieldCheck, ShieldOff } from "lucide-react";
import { registerActions, type ActionCtx } from "@/actions/registry";
import { qk } from "@/api/queries";
import type { EnvironmentView } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { router } from "@/app/router";
import { cannotBackUp, subjectOf } from "./logic";
import { localZone } from "@/gates/time";
import { cachedPitr, orToast, savePitr, takeBase, turnOff } from "./pitr/ops";
import { backUpNow } from "./ops";
import { openBackups, openRestore } from "./store";

const envOf = (c: ActionCtx) => c.envId ?? "";
const subject = (c: ActionCtx) => (c.targets.length === 1 ? subjectOf(queryClient.getQueryData<EnvironmentView>(qk.env(envOf(c))), c.targets[0]!) : undefined);
const needEnv = (c: ActionCtx) => (c.envId ? false : "Open a project first");
/** With a target: it must be backupable. Without: the sheet asks which resource. */
const check = (c: ActionCtx) => needEnv(c) || (c.targets.length > 1 ? "Select a single resource" : c.targets.length ? cannotBackUp(subject(c)) : false);
const named = (c: ActionCtx, withName: (n: string) => string, plain: string) => {
  const s = subject(c);
  return s ? withName(s.name) : plain;
};

/** Point-in-time recovery is Postgres' own; the server says what else is missing. */
const pitr = (c: ActionCtx) => {
  const s = subject(c);
  return s?.engine === "postgres" ? s : undefined;
};
const pitrOn = (c: ActionCtx) => {
  const s = subject(c);
  const v = s && cachedPitr(s);
  return check(c) || (v && !v.enabled ? "Point-in-time recovery is off: turn it on first" : false);
};

registerActions([
  {
    id: "backup.now",
    title: (c) => named(c, (n) => `Back up “${n}” now`, "Back up now…"),
    group: "Backups",
    icon: DatabaseBackup,
    keywords: ["backup", "snapshot", "dump", "save"],
    disabled: check,
    run: (c) => {
      const s = subject(c);
      return s ? backUpNow(s) : openBackups(envOf(c));
    },
  },
  {
    id: "backup.open",
    title: (c) => named(c, (n) => `Backups of “${n}”…`, "Backups…"),
    group: "Backups",
    icon: History,
    keywords: ["backup", "history", "schedule", "retention", "policy"],
    disabled: check,
    run: (c) => openBackups(envOf(c), subject(c)),
  },
  {
    id: "backup.policy",
    title: (c) => named(c, (n) => `Backup schedule of “${n}”…`, "Backup schedule…"),
    group: "Backups",
    icon: Archive,
    keywords: ["cron", "retention", "policy", "destination"],
    when: (c) => !!subject(c),
    disabled: check,
    run: (c) => openBackups(envOf(c), subject(c), "policy"),
  },
  {
    id: "backup.restore",
    title: (c) => named(c, (n) => `Restore “${n}”…`, "Restore from a backup…"),
    group: "Backups",
    icon: ArchiveRestore,
    keywords: ["recover", "rollback", "backup"],
    disabled: check,
    run: (c) => openRestore(envOf(c), subject(c)),
  },
  {
    id: "pitr.restore",
    title: (c) => named(c, (n) => `Restore “${n}” to a moment…`, "Restore to a moment…"),
    group: "Backups",
    icon: History,
    keywords: ["pitr", "point in time", "recovery", "time travel", "undo", "rewind"],
    when: (c) => !!pitr(c),
    disabled: check,
    run: (c) => openBackups(envOf(c), subject(c)),
  },
  {
    id: "pitr.on",
    title: (c) => named(c, (n) => `Protect “${n}” to the second`, "Turn on point-in-time recovery"),
    group: "Backups",
    icon: ShieldCheck,
    keywords: ["pitr", "point in time", "recovery", "wal", "archive"],
    when: (c) => !!pitr(c) && !cachedPitr(pitr(c)!)?.enabled,
    disabled: check,
    // The sheet shows what it costs and how it goes.
    run: (c) => {
      const s = subject(c);
      openBackups(envOf(c), s);
      return s && orToast(savePitr(s, { enabled: true }), "Couldn't turn on point-in-time recovery");
    },
  },
  {
    id: "pitr.base",
    title: (c) => named(c, (n) => `Take a base backup of “${n}” now`, "Take a base backup now"),
    group: "Backups",
    icon: DatabaseBackup,
    keywords: ["pitr", "point in time", "recovery"],
    when: (c) => !!pitr(c) && !!cachedPitr(pitr(c)!)?.enabled,
    disabled: pitrOn,
    run: (c) => takeBase(subject(c)!),
  },
  {
    id: "pitr.off",
    title: (c) => named(c, (n) => `Turn off point-in-time recovery of “${n}”…`, "Turn off point-in-time recovery…"),
    group: "Backups",
    icon: ShieldOff,
    keywords: ["pitr", "point in time", "disable"],
    danger: true,
    when: (c) => !!pitr(c) && !!cachedPitr(pitr(c)!)?.enabled,
    disabled: pitrOn,
    run: (c) => orToast(turnOff(subject(c)!, localZone()), "Couldn't turn off point-in-time recovery"),
  },
  {
    id: "instance.export",
    title: "Export instance…",
    group: "Backups",
    icon: HardDriveDownload,
    keywords: ["disaster recovery", "dr", "migrate", "move", "backup", "import"],
    run: () => void router.navigate({ to: "/settings/backups", search: { new: "export" } }),
  },
  {
    id: "nav.backups",
    title: "Open backup settings",
    group: "Navigate",
    icon: Archive,
    keywords: ["destinations", "s3", "policies", "system database", "export"],
    run: () => void router.navigate({ to: "/settings/backups" }),
  },
]);
