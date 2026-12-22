// The connection string on every surface of a store or queue: its menu row
// (Copy when it is on, Turn on when it is off), the same two in the palette,
// and the rows of "Connect to key-value", "Connect to queue" and "Connect a
// service", which offer it beside the data API's variables.
import { Cable, Link2 } from "lucide-react";
import { actionItem, registerActions, type Action, type ActionCtx } from "@/actions/registry";
import { qk } from "@/api/queries";
import type { ID, Resource, Variable } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { canvasHandle } from "@/canvas/handle";
import { resourceOf } from "@/canvas/ops";
import { kvOf } from "@/kv/queries";
import { queueOf } from "@/queues/queries";
import type { MenuEntry } from "@/ui/menu-types";
import { isCompatKind, refersTo } from "./logic";
import { compatOn, connectCompat, copyString, turnOn } from "./ops";

const env = (c: ActionCtx) => c.envId ?? canvasHandle.get()?.envId ?? "";
const target = (c: ActionCtx) => (c.targets.length === 1 ? resourceOf(env(c), c.targets[0]!) : undefined);
const need = (c: ActionCtx) => (c.view !== "canvas" || !canvasHandle.get() ? "Open the canvas first" : isCompatKind(target(c)?.kind) ? false : "Select a key-value store or queue first");
const keywords = ["redis", "redis_url", "sqs", "aws", "celery", "client", "url", "compat"];

const actions: Action[] = [
  {
    id: "compat.copy",
    title: "Copy connection string",
    group: "Connection string",
    icon: Link2,
    keywords,
    when: (c) => compatOn(target(c)),
    disabled: (c) => need(c) || (kvOf(c.targets[0]!) || queueOf(c.targets[0]!) ? false : "Deploy it first: its key is made then"),
    run: (c) => copyString(env(c), c.targets[0]!),
  },
  {
    id: "compat.turnOn",
    title: "Turn on connection string",
    group: "Connection string",
    icon: Cable,
    keywords,
    when: (c) => isCompatKind(target(c)?.kind) && !compatOn(target(c)),
    disabled: need,
    run: (c) => turnOn(env(c), c.targets[0]!),
  },
];
registerActions(actions);

/** The card's and panel's row: copies the string when it is on, turns it on when it is off. */
export const compatItem = (envId: ID, id: ID): MenuEntry => actionItem(compatOn(resourceOf(envId, id)) ? "compat.copy" : "compat.turnOn", { targets: [id] });

const strings = { kv: { main: "REDIS_URL", label: "REDIS_URL · Redis clients" }, queue: { main: "SQS_QUEUE_URL", label: "SQS_QUEUE_URL and AWS keys · SQS clients" } } as const;

/**
 * One service (or store) of a Connect menu. With the connection string off, a plain row that stages the data API's
 * variables; with it on, both ways in. Which one a wired service has is read from its variables once they are loaded.
 */
export function connectRow(envId: ID, r: Resource, svc: Resource, o: Omit<Extract<MenuEntry, { kind: "item" }>, "kind" | "disabled"> & { wired: string; dataApi: { key: string; label: string } }): MenuEntry {
  const { wired, dataApi, ...item } = o;
  if (!isCompatKind(r.kind) || !compatOn(r)) return { kind: "item", ...item, disabled: svc.references.includes(r.id) ? wired : false };
  const vars = queryClient.getQueryData<Variable[]>(qk.variables(svc.id));
  const uses = (key: string) => svc.references.includes(r.id) && !!vars?.some((v) => refersTo(v.value, r, key));
  const s = strings[r.kind];
  return {
    kind: "submenu",
    label: item.label,
    icon: item.icon,
    items: [
      { ...item, kind: "item", label: dataApi.label, disabled: uses(dataApi.key) ? wired : false },
      { kind: "item", label: s.label, icon: Cable, disabled: uses(s.main) ? wired : false, onSelect: () => void connectCompat(envId, r.id, svc.id) },
    ],
  };
}
