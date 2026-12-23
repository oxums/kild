// Data actions (data.*): one behaviour for the palette, the database node's
// context menu and buttons. Imported once by shell/actions.ts; keeps its
// imports light (the tab loads with the panel).
import { ArrowUpCircle, Blocks, Database, TerminalSquare, Undo2, Waves } from "lucide-react";
import { registerActions, type ActionCtx } from "@/actions/registry";
import { qk } from "@/api/queries";
import type { EnvironmentView, Resource } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { canvasHandle } from "@/canvas/handle";
import "./ha/actions";
import { isGroup } from "./ha/parts";
import { guessEngine } from "./logic";
import { openQuery, setSection, type Section } from "./store";
import { actionTitle, canGoBack, fromName, isBusy, stageOf } from "./upgrade-logic";
import { cachedUpgrade, goBack, showUpgrade, upgradesOn } from "./upgrade-ops";

const envOf = (c: ActionCtx) => c.envId ?? canvasHandle.get()?.envId ?? "";
const dbOf = (c: ActionCtx): Resource | undefined => {
  if (c.targets.length !== 1) return undefined;
  const r = queryClient.getQueryData<EnvironmentView>(qk.env(envOf(c)))?.resources.find((x) => x.id === c.targets[0]);
  return r?.kind === "database" ? r : undefined;
};

/** Why the Data tab can't open for this target, or false. */
export function cannotOpenData(c: ActionCtx): string | false {
  if (!canvasHandle.get()) return "Open the canvas first";
  if (c.targets.length !== 1) return c.targets.length ? "Select a single database" : "Select a database first";
  const r = dbOf(c);
  if (!r) return "Only databases have a Data tab";
  return r.status ? false : "Deploy it first";
}
const needPostgres = (c: ActionCtx) => cannotOpenData(c) || (guessEngine(dbOf(c)) === "postgres" ? false : "Postgres only");

function open(c: ActionCtx, s: Section) {
  const id = c.targets[0]!;
  if (s === "query") openQuery(id);
  else setSection(id, s);
  canvasHandle.get()?.openResource(id, "data");
}

const named = (c: ActionCtx, withName: (n: string) => string, plain: string) => {
  const r = dbOf(c);
  return r ? withName(r.name) : plain;
};

const isPostgres = (c: ActionCtx) => guessEngine(dbOf(c)) === "postgres";
const upgradeOf = (c: ActionCtx) => cachedUpgrade(c.targets[0] ?? "");

registerActions([
  {
    id: "data.open",
    title: (c) => named(c, (n) => `Open data of “${n}”`, "Open data"),
    group: "Data",
    icon: Database,
    keywords: ["explorer", "tables", "rows", "browse", "database", "keys", "documents", "sql"],
    when: (c) => !!dbOf(c),
    disabled: cannotOpenData,
    run: (c) => open(c, "browse"),
  },
  {
    id: "data.query",
    title: (c) => named(c, (n) => `Query “${n}”…`, "Query…"),
    group: "Data",
    icon: TerminalSquare,
    keywords: ["sql", "console", "select", "redis-cli", "mongo", "run"],
    when: (c) => !!dbOf(c),
    disabled: cannotOpenData,
    run: (c) => open(c, "query"),
  },
  {
    id: "data.pooling",
    title: (c) => named(c, (n) => `Pooling of “${n}”…`, "Pooling…"),
    group: "Data",
    icon: Waves,
    keywords: ["pgbouncer", "pooler", "connections", "postgres"],
    when: (c) => guessEngine(dbOf(c)) === "postgres",
    disabled: needPostgres,
    run: (c) => open(c, "pooling"),
  },
  {
    id: "data.extensions",
    title: (c) => named(c, (n) => `Extensions of “${n}”…`, "Extensions…"),
    group: "Data",
    icon: Blocks,
    keywords: ["pgvector", "postgis", "pg_cron", "create extension", "postgres"],
    when: (c) => guessEngine(dbOf(c)) === "postgres",
    disabled: needPostgres,
    run: (c) => open(c, "extensions"),
  },
  {
    // One entry for the next step of the phase: upgrade, show what runs, go on after a rehearsal.
    id: "data.upgrade",
    title: (c) => actionTitle(upgradeOf(c), upgradesOn()),
    group: "Data",
    icon: ArrowUpCircle,
    keywords: ["postgres", "major", "version", "pg_upgrade", "rehearse", "migrate"],
    when: isPostgres,
    disabled: (c) => {
      const s = upgradeOf(c);
      if (!isPostgres(c)) return "Postgres only";
      if (isGroup(dbOf(c))) return "Not for a high-availability group yet: go back to a single Postgres first";
      if (!dbOf(c)?.status) return "Deploy it first";
      return !upgradesOn() && (!s || stageOf(s, false, false) === "off") ? "Turned off by the setting pgupgrade.enabled" : false;
    },
    run: (c) => showUpgrade({ envId: envOf(c), id: c.targets[0]! }),
  },
  {
    id: "data.upgrade_back",
    title: (c) => {
      const run = upgradeOf(c)?.run;
      return run ? `Go back to Postgres ${fromName(run)}…` : "Go back to the old Postgres…";
    },
    group: "Data",
    icon: Undo2,
    keywords: ["postgres", "revert", "undo", "downgrade", "upgrade"],
    when: (c) => isPostgres(c) && !!upgradeOf(c)?.run?.canRevert,
    disabled: (c) => (canGoBack(upgradeOf(c)) ? false : isBusy(upgradeOf(c)) ? "Something runs already: wait for it, or stop it" : "There is no upgrade to go back from"),
    run: (c) => goBack({ envId: envOf(c), id: c.targets[0]! }),
  },
]);
