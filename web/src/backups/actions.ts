// Backup actions (backup.*, restore.*, instance.export): one behaviour for the
// palette, the canvas menus (volume tab, database node) and buttons. Imported
// once by shell/actions.ts; keeps its imports light (the screens load lazily).
import { Archive, ArchiveRestore, DatabaseBackup, HardDriveDownload, History } from "lucide-react";
import { registerActions, type ActionCtx } from "@/actions/registry";
import { qk } from "@/api/queries";
import type { EnvironmentView } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { router } from "@/app/router";
import { cannotBackUp, subjectOf } from "./logic";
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
