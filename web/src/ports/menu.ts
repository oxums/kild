// The port's context menu: Proxy through and Switch to, each with every server.
// Nothing is tried just because a menu opens. A server nobody tried yet, or that
// failed when it was tried, is tried when it is picked.
import { MoveRight, Server, Undo2, Waypoints } from "lucide-react";
import { queryClient } from "@/app/queryClient";
import type { PublicDomain, RoutePort } from "@/api/types";
import type { PlacementOptions } from "@/nodes/placement-api";
import { pk } from "@/nodes/placement-queries";
import type { MenuEntry } from "@/ui/menu-types";
import { portServersKey, type PortServers, type PortSwitch, type Proto } from "./api";
import { choicesOf, SERVER, serverLabel, type Choice } from "./logic";
import { askProxy, showSwitch, switchTo, type PortRef, type To } from "./ops";

interface Asked {
  of: PortRef;
  d: PublicDomain;
  /** What a running deployment says of it. */
  port?: RoutePort;
  service: string;
  moving?: PortSwitch;
  /** Why nothing can be changed. */
  readOnly: string | false;
  /** Its address now, which ends when it opens elsewhere. */
  at?: string;
  /** It opens there from now on. */
  onVia(to: string): void;
}

/** Empty with one machine. */
export function portMenu({ of, d, port, service, moving, readOnly, at, onVia }: Asked): MenuEntry[] {
  const options = queryClient.getQueryData<PlacementOptions>(pk.options);
  if (!options?.on) return [];
  const stuck = port?.state === "proxied" || port?.state === "unreachable";
  const works = !!port && !stuck && port.state !== "error";
  const via = d.via ?? SERVER;
  const known = queryClient.getQueryData<PortServers>(portServersKey(of.resourceId, of.kind, of.port));
  const lists = known && choicesOf(known, of.kind as Proto, stuck);
  const off = readOnly || (d.closed ? "The public port is closed: open it again first" : moving ? `It is on its way to ${moving.toName}` : false);
  const proxy = (to: To) => void askProxy(of, to, works, at).then((ok) => ok && onVia(to.id));
  const run = (to: To) => void switchTo(of, to, service);
  const away = (s: { id: string }) => !d.via || s.id !== SERVER; // "Open here again" is that one
  const nodes = options.nodes.map((n) => ({ ...n, name: n.id === SERVER ? "server" : n.name }));
  // Only what is known now disables a row. What an earlier try said may be over, so it can be tried again.
  const never = (id: string, runs: boolean): string | false => {
    const n = nodes.find((x) => x.id === id);
    return runs && n && !n.usable ? (n.reason ?? "It takes no new work now") : n?.noPorts ? "It carries no ports of others" : false;
  };
  const rows = (pick: (to: To) => void, tried: readonly Choice[] | undefined, runs: boolean): MenuEntry[] => {
    const list = tried?.map(({ s, why }) => ({ id: s.id, name: s.name, label: [serverLabel(s), why && "try again"].filter(Boolean).join(" · ") })) ?? nodes.filter((n) => runs || n.id !== via).map((n) => ({ id: n.id, name: n.name, label: [n.name, n.region].filter(Boolean).join(" · ") }));
    return list
      .filter((n) => runs || away(n))
      .map((n) => ({ kind: "item" as const, label: n.label, icon: Server, disabled: never(n.id, runs), onSelect: () => pick(n) }))
      .sort((a, b) => Number(!!a.disabled) - Number(!!b.disabled));
  };
  const runs = rows(run, lists?.run, true);
  const others = rows(proxy, lists?.proxy, false);
  const menu: MenuEntry[] = [
    { kind: "submenu", label: "Proxy through", icon: Waypoints, disabled: off || (others.length ? false : "There is no other server for it"), items: others },
    { kind: "submenu", label: "Switch to", icon: MoveRight, disabled: off || (!port ? "It does not run now: set where it runs under Resources" : runs.length ? false : "There is no other server for it"), items: runs },
  ];
  if (moving) menu.push({ kind: "item", label: "Show the switch", icon: MoveRight, onSelect: () => showSwitch(moving) });
  if (d.via) menu.push({ kind: "item", label: "Open here again", icon: Undo2, disabled: off, onSelect: () => proxy({ id: SERVER, name: "server" }) });
  return menu;
}
