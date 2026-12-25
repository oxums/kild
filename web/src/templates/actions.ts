// Template actions: connecting a service to a database (D42: wires come from
// references, so the action says what it does: "Add DATABASE_URL to…", "Use a
// database…") and .env import. Registered once from shell/actions.ts; the
// canvas menus show the same choices as submenus (connectMenu, databaseMenu).
import { Cable, DatabaseZap, FileInput, Plus } from "lucide-react";
import type { MouseEvent as ReactMouseEvent } from "react";
import { actionItem, registerActions, type ActionCtx } from "@/actions/registry";
import { qk } from "@/api/queries";
import type { EnvironmentView, ID, Resource, VariableCatalog } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { canvasHandle } from "@/canvas/handle";
import { whole } from "@/data/ha/parts";
import { catalogKey } from "@/panel/vars/catalog";
import { openContextMenu } from "@/ui/context-menu";
import type { MenuEntry } from "@/ui/menu-types";
import { connectKey, guessConnectKey } from "./logic";
import { connectTo } from "./ops";
import { openEnvImport } from "./store";
// The hub and Save as template (nav.templates, env.saveTemplate).
import "./hub/actions";

const envOf = (c: ActionCtx) => c.envId ?? canvasHandle.get()?.envId ?? "";
const resources = (envId: ID) => queryClient.getQueryData<EnvironmentView>(qk.env(envId))?.resources ?? [];
const isDb = (r?: Resource) => r?.kind === "database";
/** What can take a connection variable: anything that runs code. */
const isClient = (r?: Resource) => !!r && r.kind !== "database" && r.kind !== "volume" && r.kind !== "bucket" && r.kind !== "queue" && r.kind !== "kv" && r.kind !== "vm";
const byName = (a: Resource, b: Resource) => a.name.localeCompare(b.name);

/** The variable a database hands out: from the reference catalog when loaded, else guessed from its image. */
export function connectVarOf(envId: ID, db: Resource): string {
  const cat = queryClient.getQueryData<VariableCatalog>(catalogKey(envId));
  return connectKey(cat?.resources.find((r) => r.id === db.id)) ?? guessConnectKey(db);
}

/** Items: each service that can use `db`; one that already references it says so. */
function clientItems(envId: ID, db: Resource): MenuEntry[] {
  return whole(resources(envId))
    .filter(isClient)
    .sort(byName)
    .map((r) => ({
      kind: "item",
      label: r.name,
      disabled: r.references.includes(db.id) ? `Already uses ${db.name}` : false,
      onSelect: () => void connectTo(envId, db.id, r.id),
    }));
}

function dbItems(envId: ID, svc: Resource): MenuEntry[] {
  return whole(resources(envId))
    .filter(isDb)
    .sort(byName)
    .map((r) => ({
      kind: "item",
      label: `${r.name} · ${connectVarOf(envId, r)}`,
      disabled: svc.references.includes(r.id) ? "Already uses it" : false,
      onSelect: () => void connectTo(envId, r.id, svc.id),
    }));
}

const newDb = (svc: Resource): MenuEntry => ({ kind: "item", label: "New database…", icon: Plus, onSelect: () => canvasHandle.get()?.openAdd("database", { connectTo: svc.id }) });

/** A database node's "Add DATABASE_URL to ▸" submenu. */
export function connectMenu(envId: ID, dbId: ID): MenuEntry {
  const db = resources(envId).find((r) => r.id === dbId);
  const items = db ? clientItems(envId, db) : [];
  return {
    kind: "submenu",
    label: db ? `Add ${connectVarOf(envId, db)} to` : "Add connection URL to",
    icon: Cable,
    disabled: !db ? "Not found" : items.length ? false : "No services in this environment yet: add one first",
    items: [{ kind: "label", label: "Staged on the service; draws the wire" }, ...items],
  };
}

/** A service node's "Use a database ▸" submenu. */
export function databaseMenu(envId: ID, serviceId: ID): MenuEntry {
  const svc = resources(envId).find((r) => r.id === serviceId);
  const items = svc ? dbItems(envId, svc) : [];
  return {
    kind: "submenu",
    label: "Use a database",
    icon: DatabaseZap,
    disabled: !svc ? "Not found" : false,
    items: svc ? [...(items.length ? items : [{ kind: "label", label: "No databases yet" } as MenuEntry]), { kind: "separator" }, newDb(svc)] : [],
  };
}

/** The node's connect submenu: databases hand out their URL, services pick a database. */
export function nodeConnectMenu(envId: ID, id: ID): MenuEntry | null {
  const r = resources(envId).find((x) => x.id === id);
  if (isDb(r)) return connectMenu(envId, id);
  if (isClient(r)) return databaseMenu(envId, id);
  return null;
}

/** From the palette: the same choices as a menu in the middle of the screen. */
function menuAtCentre(entries: MenuEntry[]) {
  openContextMenu({ clientX: Math.round(window.innerWidth / 2), clientY: Math.round(window.innerHeight / 3) }, entries);
}

const one = (c: ActionCtx) => (c.targets.length === 1 ? resources(envOf(c)).find((r) => r.id === c.targets[0]) : undefined);
const needCanvas = (c: ActionCtx) => (c.view !== "canvas" || !canvasHandle.get() ? "Open the canvas first" : false);

registerActions([
  {
    id: "database.addUrlTo",
    title: (c) => {
      const r = one(c);
      return r && isDb(r) ? `Add ${connectVarOf(envOf(c), r)} of “${r.name}” to…` : "Add a database's URL to a service…";
    },
    group: "Database",
    icon: Cable,
    keywords: ["connect", "link", "wire", "database_url", "redis_url", "reference"],
    when: (c) => isDb(one(c)),
    disabled: (c) => {
      const r = one(c);
      return needCanvas(c) || (!isDb(r) ? "Select a database first" : resources(envOf(c)).some(isClient) ? false : "No services in this environment yet: add one first");
    },
    run: (c) => menuAtCentre([{ kind: "label", label: `Add ${connectVarOf(envOf(c), one(c)!)} to` }, ...clientItems(envOf(c), one(c)!)]),
  },
  {
    id: "service.useDatabase",
    title: (c) => (one(c) ? `Use a database in “${one(c)!.name}”…` : "Use a database…"),
    group: "Service",
    icon: DatabaseZap,
    keywords: ["connect", "link", "wire", "database_url", "postgres", "redis", "reference"],
    when: (c) => isClient(one(c)),
    disabled: (c) => needCanvas(c) || (!isClient(one(c)) ? "Select a service first" : false),
    run: (c) => {
      const svc = one(c)!;
      const items = dbItems(envOf(c), svc);
      menuAtCentre([{ kind: "label", label: `Use a database in ${svc.name}` }, ...items, ...(items.length ? [{ kind: "separator" } as MenuEntry] : []), newDb(svc)]);
    },
  },
  {
    id: "variables.importEnv",
    title: (c) => (one(c) ? `Import .env into “${one(c)!.name}”…` : "Import .env…"),
    group: "Variables",
    icon: FileInput,
    keywords: ["dotenv", "env file", "variables", "paste", "upload"],
    disabled: needCanvas,
    run: (c) => openEnvImport({ envId: envOf(c), resourceId: isClient(one(c)) || isDb(one(c)) ? one(c)!.id : undefined }),
  },
  {
    id: "variables.importShared",
    title: "Import .env as shared variables…",
    group: "Variables",
    icon: FileInput,
    keywords: ["dotenv", "env file", "shared", "environment", "variables"],
    disabled: needCanvas,
    run: (c) => openEnvImport({ envId: envOf(c) }),
  },
]);

/** Right-click on the Variables tab's empty space: its primary actions (rows have their own menu). */
export function openVariablesMenu(e: ReactMouseEvent, resourceId: ID, onNew: () => void) {
  openContextMenu(e, [{ kind: "item", label: "New variable", icon: Plus, onSelect: onNew }, actionItem("variables.importEnv", { targets: [resourceId] })]);
}
