// The context menu of a node, the same entries as its "more" button: the
// fastest first, what removes something last and on its own. What cannot be
// done now stays in place with the reason (never hidden, so nothing jumps).
import { Activity, Ban, Cable, CircleCheckBig, Copy, Cpu, Gauge, Globe, Hammer, Hash, ListChecks, MapPin, MemoryStick, PanelRightOpen, PauseCircle, Pencil, Plus, Replace, RotateCw, Route, SlidersHorizontal, Stethoscope, Tag, TerminalSquare, Trash2, Truck, Undo2, Unplug, Waypoints } from "lucide-react";
import { router } from "@/app/router";
import type { MenuEntry } from "@/ui/menu-types";
import type { MachineEmulation, MeshOverview, MeshPath, Node, Via } from "./api";
import { away, cannotRemove, cannotUpdate, dataStays, isBuild, labelsOf, ONLY_BUILDS, onlyBuilds, regionsOf, rest, ROLES, viasOf, WAYS } from "./logic";
import { addressesText, cannotRelay, envCount } from "./mesh-logic";
import * as ops from "./ops";

/** What only the page can do: its sheets and dialogs. */
export interface PageActions {
  open(n: Node): void;
  rename(n: Node): void;
  replace(n: Node): void;
  /** What its swap is, and who manages it. */
  swap(n: Node): void;
  /** TCP needs an address of this server first: its page asks for that. */
  asksAddress?(n: Node): boolean;
  /** The ways a machine can connect here; missing: TCP and HTTP. */
  vias?: readonly Via[];
  /** Which processors' images the machines run, once that is known. */
  emulation?: readonly MachineEmulation[];
  /** Why nobody knows. */
  emulationError?: unknown;
}

const sep: MenuEntry = { kind: "separator" };
/** Where other machines or people find it: how it connects, else its own first address. */
export const addressOf = (n: Node) => n.address ?? n.addresses?.[0] ?? "";

/** What it is for, one click each. The server says first what that means, where somebody has to know. */
const roleMenu = (n: Node): MenuEntry => ({
  kind: "submenu",
  label: "What it is for",
  icon: Hammer,
  items: ROLES.map(({ role, title }): MenuEntry => ({ kind: "item", label: title, checked: n.role === role, onSelect: () => n.role !== role && void ops.setRole(n, role) })),
});
/** Why something for services is of no use there, or false. */
const noServices = (n: Node) => !n.server && onlyBuilds(n) && ONLY_BUILDS;

/** The regions there are, one click each; another one is typed on the node's own page. */
function regionMenu(n: Node, all: readonly Node[], a: PageActions): MenuEntry {
  const names = regionsOf(all);
  const pick = (label: string, region: string): MenuEntry => ({ kind: "item", label, checked: (n.region ?? "") === region, onSelect: () => (n.region ?? "") !== region && void ops.setRegion(n, region).catch(() => {}) });
  return { kind: "submenu", label: "Region", icon: MapPin, disabled: noServices(n), items: [...(names.length ? [...names.map((r) => pick(r, r)), pick("No region", ""), sep] : []), { kind: "item", label: "New region…", icon: Plus, onSelect: () => a.open(n) }] };
}

/** The labels there are, each on or off with a click; another one is typed on the node's own page. */
function labelMenu(n: Node, all: readonly Node[], a: PageActions): MenuEntry {
  const has = (l: string) => !!n.labels?.includes(l);
  const names = labelsOf(all);
  return { kind: "submenu", label: "Labels", icon: Tag, items: [...names.map((l): MenuEntry => ({ kind: "item", label: l, checked: has(l), onSelect: () => void (has(l) ? ops.removeLabel(n, l) : ops.addLabel(n, l)).catch(() => {}) })), ...(names.length ? [sep] : []), { kind: "item", label: "New label…", icon: Plus, onSelect: () => a.open(n) }] };
}

/** The other processors' images, one click each; what a machine cannot do says why on its own page. */
function emulationMenu(n: Node, a: PageActions): MenuEntry {
  const m = a.emulation?.find((x) => x.node === n.id);
  return {
    kind: "submenu",
    label: "Emulation",
    icon: Cpu,
    disabled: !m ? "Not known yet" : m.stale || !m.emulators.length ? "The machine does not answer now" : !m.emulators.some((x) => x.state === "on") && noServices(n),
    items: (m?.emulators ?? []).map((x) => ops.emulationEntry(m!, x, () => a.open(n))),
  };
}

/** How it connects: another way is one click. TCP opens its page where that has to ask for an address. */
function viaMenu(n: Node, a: PageActions): MenuEntry {
  const item = (via: Via): MenuEntry => {
    const asks = via === "tcp" && n.via !== via && a.asksAddress?.(n);
    return { kind: "item", label: WAYS[via].title + (asks ? "…" : ""), checked: n.via === via, onSelect: () => n.via !== via && void (asks ? a.open(n) : ops.setVia(n, via).catch(() => {})) };
  };
  return { kind: "submenu", label: "Connection", icon: Cable, disabled: n.blocked ? n.blocked.switches && "It is changing now" : away(n), items: (a.vias ?? viasOf(undefined)).map(item) };
}

/** The same dialog, which begins with what there is to do. */
const swapItem = (n: Node, a: PageActions): MenuEntry => ({ kind: "item", label: n.usage && !n.usage.swapTotal ? "Add swap file…" : "Manage swap…", icon: MemoryStick, disabled: away(n), onSelect: () => a.swap(n) });

export function nodeMenu(n: Node, all: readonly Node[], serverVersion: string, a: PageActions): MenuEntry[] {
  const address = addressOf(n);
  const open: MenuEntry = { kind: "item", label: "Open", icon: PanelRightOpen, onSelect: () => a.open(n) };
  const copyAddress: MenuEntry = { kind: "item", label: "Copy address", icon: Copy, disabled: address ? false : "Its address is not known yet", onSelect: () => void ops.copy(address, "the address") };
  if (n.server)
    return [
      open,
      { kind: "item", label: "Run checks", icon: Stethoscope, onSelect: () => void router.navigate({ to: "/doctor" }) },
      { kind: "item", label: "Open capacity", icon: Gauge, onSelect: () => void router.navigate({ to: "/capacity" }) },
      copyAddress,
      ...(all.length > 1 ? [roleMenu(n), regionMenu(n, all, a), labelMenu(n, all, a)] : []),
      emulationMenu(n, a),
      swapItem(n, a),
      sep,
      { kind: "item", label: "Where new sandboxes run…", icon: SlidersHorizontal, onSelect: () => void router.navigate({ to: "/settings", hash: "sandbox.node" }) },
      sep,
      { kind: "item", label: "Remove…", icon: Trash2, danger: true, disabled: "Kild itself runs on this machine", onSelect: () => {} },
    ];
  const drain = n.drain;
  return [
    open,
    { kind: "item", label: "Run checks", icon: ListChecks, disabled: n.checking ? "They are running" : away(n), onSelect: () => void ops.checkFromMenu(n) },
    copyAddress,
    { kind: "item", label: "Rename…", icon: Pencil, onSelect: () => a.rename(n) },
    roleMenu(n),
    viaMenu(n, a),
    regionMenu(n, all, a),
    labelMenu(n, all, a),
    emulationMenu(n, a),
    swapItem(n, a),
    { kind: "item", label: "Serves public traffic", icon: Globe, checked: n.public, disabled: !n.public && noServices(n), onSelect: () => void ops.setPublic(n, !n.public) },
    { kind: "item", label: "Carries ports of others", icon: Waypoints, checked: n.carriesPorts, onSelect: () => void ops.setCarriesPorts(n, !n.carriesPorts) },
    sep,
    n.cordoned
      ? { kind: "item", label: "Allow new work", icon: CircleCheckBig, onSelect: () => void ops.setCordon(n, false) }
      : { kind: "item", label: "Stop new work", icon: Ban, onSelect: () => void ops.setCordon(n, true) },
    ...(drain && !drain.done
      ? [
          { kind: "item", label: "Cancel drain", icon: Undo2, onSelect: () => void ops.cancelDrain(n) } as MenuEntry,
          { kind: "item", label: `${rest(n)} the rest now…`, icon: PauseCircle, disabled: away(n), onSelect: () => void ops.drainNode(n, true) } as MenuEntry,
        ]
      : [{ kind: "item", label: "Move work away…", icon: Truck, disabled: drain ? "Nothing runs there any more" : away(n), onSelect: () => void ops.drainNode(n) } as MenuEntry]),
    { kind: "item", label: n.updating ? "Updating…" : "Update", icon: RotateCw, disabled: cannotUpdate(n, all, serverVersion), onSelect: () => void ops.updateNode(n, serverVersion) },
    sep,
    { kind: "item", label: "Replace this machine…", icon: Replace, onSelect: () => a.replace(n) },
    { kind: "item", label: "Remove…", icon: Trash2, danger: true, disabled: cannotRemove(n) || dataStays(n), onSelect: () => void ops.removeNode(n) },
    // A machine somebody else controls may claim to delete its work forever. Without work, Remove is already enough, and a build leaves nothing there.
    ...(!n.stale && n.work.some((w) => !isBuild(w)) ? [{ kind: "item", label: "Remove without stopping its work…", icon: Unplug, danger: true, onSelect: () => void ops.removeNode(n, true) } as MenuEntry] : []),
  ];
}

const setting = (key: string) => void router.navigate({ to: "/settings", hash: key });

/** The menu of a line in the network, of its label and of its row; the path's sheet has the same behind "more". */
export function pathMenu(p: MeshPath, o: MeshOverview): MenuEntry[] {
  const firewall = !p.command || /\b(ufw|firewall-cmd|nft)\b/.test(p.command);
  const addresses = addressesText(p, o.members);
  return [
    { kind: "item", label: "Open", icon: PanelRightOpen, onSelect: () => ops.openPath(p.id) },
    { kind: "item", label: "Test path", icon: Activity, onSelect: () => void ops.testFromMenu(p) },
    {
      kind: "item",
      label: firewall ? "Copy firewall command" : "Copy command",
      icon: TerminalSquare,
      disabled: p.command ? false : p.fix ? "This fix isn't a command" : "Nothing to fix",
      onSelect: () => void ops.copy(p.command ?? "", "the command"),
    },
    { kind: "item", label: "Copy addresses", icon: Copy, disabled: addresses ? false : "Their addresses are not known yet", onSelect: () => void ops.copy(addresses, "the addresses") },
    sep,
    { kind: "item", label: "Prefer relay", icon: Route, checked: p.preferRelay, disabled: cannotRelay(p, o.relay), onSelect: () => void ops.relayPath(p, !p.preferRelay) },
    { kind: "item", label: "Relay settings…", icon: SlidersHorizontal, onSelect: () => setting("mesh.relay") },
  ];
}

/** The menu of the whole network. showMoves: opens the list of environments that move. */
export function meshMenu(o: MeshOverview | undefined, showMoves: () => void): MenuEntry[] {
  const off = o?.on ? false : "There is no network between the machines now";
  return [
    { kind: "item", label: "Environments that move…", icon: MapPin, disabled: off || (envCount(o!.moves) ? false : "None has to move"), onSelect: showMoves },
    { kind: "item", label: "Relay settings…", icon: Route, onSelect: () => setting("mesh.relay") },
    { kind: "item", label: "Address ranges…", icon: SlidersHorizontal, onSelect: () => setting("network.ipv4_pool") },
    sep,
    { kind: "item", label: "Renumber addresses…", icon: Hash, danger: true, disabled: off, onSelect: () => void ops.renumber(o!, showMoves) },
  ];
}
