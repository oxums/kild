// "Connect to key-value": a service, function or cron card's submenu listing
// the environment's key-value stores; picking one stages <NAME>_KV_URL and
// <NAME>_KV_TOKEN as references (D42: the reference draws the wire). The
// store's card has the same list the other way round ("Connect a service").
// While the store's connection string is on, each row also offers REDIS_URL.
import { Cable, KeyRound } from "lucide-react";
import { runAction } from "@/actions/registry";
import { qk } from "@/api/queries";
import type { EnvironmentView, ID, Resource } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { whole } from "@/data/ha/parts";
import { connectRow } from "@/compat/menus";
import { isQueueClient } from "@/queues/connect";
import type { MenuEntry } from "@/ui/menu-types";
import { connectVariables } from "./logic";
import { connectToKV } from "./ops";

const resources = (envId: ID) => queryClient.getQueryData<EnvironmentView>(qk.env(envId))?.resources ?? [];
const dataApi = { key: "KV_URL", label: "KV_URL and KV_TOKEN · Kild's SDK" };
const byName = (a: Resource, b: Resource) => a.name.localeCompare(b.name);
/** What can read and write: anything that runs code (the same rule as queues). */
export const isKVClient = isQueueClient;

/** One row per store of the environment; one the service already references says so. */
export function connectKVItems(envId: ID, serviceId: ID): MenuEntry[] {
  const svc = resources(envId).find((r) => r.id === serviceId);
  const stores = resources(envId).filter((r) => r.kind === "kv").sort(byName);
  if (!svc) return [];
  if (!stores.length)
    return [
      { kind: "label", label: "No key-value stores in this environment yet" },
      { kind: "item", label: "Add key-value store", icon: KeyRound, onSelect: () => void runAction("canvas.addKV") },
    ];
  return [
    { kind: "label", label: "Stages KV_URL and KV_TOKEN; draws the wire" },
    ...stores.map(
      (s): MenuEntry =>
        connectRow(envId, s, svc, {
          label: `${s.name} · ${Object.keys(connectVariables(s.name))[0]}`,
          icon: KeyRound,
          wired: `${svc.name} already uses ${s.name}`,
          dataApi,
          onSelect: () => void connectToKV(envId, s.id, svc.id),
        }),
    ),
  ];
}

/** A service, function or cron card's "Connect to key-value" submenu; null on other cards. */
export function connectKVMenu(envId: ID, serviceId: ID): MenuEntry | null {
  if (!isKVClient(resources(envId).find((r) => r.id === serviceId))) return null;
  return { kind: "submenu", label: "Connect to key-value", icon: Cable, items: connectKVItems(envId, serviceId) };
}

/** A store card's "Connect a service" submenu: the same staging, picked from the store's side. */
export function connectServiceMenu(envId: ID, kvId: ID): MenuEntry {
  const s = resources(envId).find((r) => r.id === kvId);
  const clients = whole(resources(envId)).filter(isKVClient).sort(byName);
  return {
    kind: "submenu",
    label: "Connect a service",
    icon: Cable,
    disabled: !s ? "Not found" : clients.length ? false : "No services or functions in this environment yet: add one first",
    items: s
      ? [
          { kind: "label", label: `Stages ${Object.keys(connectVariables(s.name)).join(" and ")}` },
          ...clients.map(
            (r): MenuEntry => connectRow(envId, s, r, { label: r.name, wired: `Already uses ${s.name}`, dataApi, onSelect: () => void connectToKV(envId, s.id, r.id) }),
          ),
        ]
      : [],
  };
}
