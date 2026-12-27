// "Connect to queue": a submenu of a function's Connections, listing the
// environment's queues; picking one stages <NAME>_QUEUE_URL and
// <NAME>_QUEUE_TOKEN as references (D42: the reference draws the wire). The
// queue's card has the same list the other way round ("Connect a service").
// While the queue's connection string is on, each row also offers its SQS variables.
import { Cable, Inbox } from "lucide-react";
import { runAction } from "@/actions/registry";
import { qk } from "@/api/queries";
import type { EnvironmentView, ID, Resource } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { whole } from "@/data/ha/parts";
import { connectRow } from "@/compat/menus";
import type { MenuEntry } from "@/ui/menu-types";
import { connectVariables } from "./logic";
import { connectToQueue } from "./ops";

const resources = (envId: ID) => queryClient.getQueryData<EnvironmentView>(qk.env(envId))?.resources ?? [];
const dataApi = { key: "QUEUE_URL", label: "QUEUE_URL and QUEUE_TOKEN · Kild's SDK" };
const byName = (a: Resource, b: Resource) => a.name.localeCompare(b.name);
/** What can publish or consume: anything that runs code. */
export const isQueueClient = (r?: Resource) => r?.kind === "service" || r?.kind === "function" || r?.kind === "cron";

/** One row per queue of the environment; one the service already references says so. */
export function connectQueueItems(envId: ID, serviceId: ID): MenuEntry[] {
  const svc = resources(envId).find((r) => r.id === serviceId);
  const queues = resources(envId).filter((r) => r.kind === "queue").sort(byName);
  if (!svc) return [];
  if (!queues.length)
    return [
      { kind: "label", label: "No queues in this environment yet" },
      { kind: "item", label: "Add queue", icon: Inbox, onSelect: () => void runAction("canvas.addQueue") },
    ];
  return [
    { kind: "label", label: "Stages QUEUE_URL and QUEUE_TOKEN; draws the wire" },
    ...queues.map(
      (q): MenuEntry =>
        connectRow(envId, q, svc, {
          label: `${q.name} · ${Object.keys(connectVariables(q.name))[0]}`,
          icon: Inbox,
          wired: `${svc.name} already uses ${q.name}`,
          dataApi,
          onSelect: () => void connectToQueue(envId, q.id, svc.id),
        }),
    ),
  ];
}

/** A service, function or cron card's "Connect to queue" submenu; null on other cards. */
export function connectQueueMenu(envId: ID, serviceId: ID): MenuEntry | null {
  if (!isQueueClient(resources(envId).find((r) => r.id === serviceId))) return null;
  return { kind: "submenu", label: "Connect to queue", icon: Cable, items: connectQueueItems(envId, serviceId) };
}

/** A queue card's "Connect a service" submenu: the same staging, picked from the queue's side. */
export function connectServiceMenu(envId: ID, queueId: ID): MenuEntry {
  const q = resources(envId).find((r) => r.id === queueId);
  const clients = whole(resources(envId)).filter(isQueueClient).sort(byName);
  return {
    kind: "submenu",
    label: "Connect a service",
    icon: Cable,
    disabled: !q ? "Not found" : clients.length ? false : "No services or functions in this environment yet: add one first",
    items: q
      ? [
          { kind: "label", label: `Stages ${Object.keys(connectVariables(q.name)).join(" and ")}` },
          ...clients.map(
            (r): MenuEntry => connectRow(envId, q, r, { label: r.name, wired: `Already uses ${q.name}`, dataApi, onSelect: () => void connectToQueue(envId, q.id, r.id) }),
          ),
        ]
      : [],
  };
}
