// The context menus of the Instances page; every entry is also behind "more"
// and what is used most has its own button on the card.
import { Activity, CircleArrowUp, Copy, Eye, ExternalLink, KeyRound, ListChecks, Pencil, RefreshCw, ShieldOff, SlidersHorizontal, Trash2 } from "lucide-react";
import { router } from "@/app/router";
import type { MenuEntry } from "@/ui/menu-types";
import type { AllowedOrigin, InstanceInfo, PeerList, PeerView } from "./api";
import { updatable, type Asked, type PlacedAlert } from "./logic";
import * as ops from "./ops";
import { cardMenu, type SignInActions } from "./signin/menus";

export interface PageActions {
  signIn(v: PeerView): void;
  rename(v: PeerView | "self"): void;
  checksFromHere(v: PeerView): void;
  /** The id of the one a run updates now; undefined: nothing runs. Handed in, because the compiler keeps what a card worked out until its props change. */
  updating?: string;
  /** One sign-in for several instances. */
  one: SignInActions;
}
const sep: MenuEntry = { kind: "separator" };

/** Why it cannot be updated from here now; false when it can. */
export function cannotUpdate(info: InstanceInfo | undefined, a: Pick<PageActions, "updating">): string | false {
  if (a.updating !== undefined) return "An update is running";
  if (!info) return "It has to answer this page first";
  if (!info.admin) return "Only its admins may update it";
  if (!info.update?.available) return "It runs the newest version it knows of";
  if (!info.mayUpdate) return "You did not allow updates when you signed in there. Sign in again and tick Install updates here";
  if (!info.update.ready) return "It cannot be updated from a dashboard. On its server: sudo kild update";
  return false;
}

export function peerMenu(v: PeerView, asked: Asked | undefined, list: PeerList, a: PageActions): MenuEntry[] {
  const p = v.peer;
  const info = asked?.state === "ok" ? asked.info : undefined;
  return [
    { kind: "item", label: "Open its dashboard", icon: ExternalLink, onSelect: () => ops.openThere(p.url) },
    { kind: "item", label: v.access.signedIn ? "Sign in again…" : "Sign in…", icon: KeyRound, onSelect: () => a.signIn(v) },
    { kind: "item", label: "Check now", icon: RefreshCw, onSelect: () => void ops.checkNow(v) },
    { kind: "item", label: updatable(info) ? `Update to ${info!.update!.latest}…` : "Update…", icon: CircleArrowUp, disabled: cannotUpdate(info, a), onSelect: () => void ops.updateAll(list, [{ view: v, info: info! }], false) },
    sep,
    ...cardMenu(v, a.one),
    sep,
    { kind: "item", label: "Watch from here", icon: Eye, checked: p.watch, onSelect: () => void ops.setWatch(v, !p.watch) },
    { kind: "item", label: "Run its checks from here…", icon: ListChecks, onSelect: () => a.checksFromHere(v) },
    { kind: "item", label: "Rename…", icon: Pencil, onSelect: () => a.rename(v) },
    { kind: "item", label: "Copy address", icon: Copy, onSelect: () => void ops.copy(p.url, "the address") },
    sep,
    { kind: "item", label: "Remove…", icon: Trash2, danger: true, onSelect: () => void ops.removePeer(v) },
  ];
}

export function selfMenu(list: PeerList, a: PageActions): MenuEntry[] {
  return [
    { kind: "item", label: "Rename…", icon: Pencil, onSelect: () => a.rename("self") },
    { kind: "item", label: "Update…", icon: CircleArrowUp, disabled: cannotUpdate(list.self, a), onSelect: () => void ops.updateAll(list, [], true) },
    { kind: "item", label: "Run checks", icon: Activity, onSelect: () => void router.navigate({ to: "/doctor" }) },
    { kind: "item", label: "Copy address", icon: Copy, onSelect: () => void ops.copy(list.self.address || location.origin, "the address") },
    sep,
    { kind: "item", label: "Settings of this page", icon: SlidersHorizontal, onSelect: () => void router.navigate({ to: "/settings", hash: "peers.enabled" }) },
  ];
}

export const alertMenu = (a: PlacedAlert): MenuEntry[] => [
  { kind: "item", label: `Open on ${a.instance}`, icon: ExternalLink, onSelect: () => ops.openThere(a.link) },
  { kind: "item", label: "Copy link", icon: Copy, onSelect: () => void ops.copy(a.link, "the link") },
  { kind: "item", label: "Copy text", icon: Copy, onSelect: () => void ops.copy([a.name, a.message].filter(Boolean).join(": "), "the text") },
];

export const originMenu = (o: AllowedOrigin): MenuEntry[] => [
  { kind: "item", label: "Open its dashboard", icon: ExternalLink, onSelect: () => ops.openThere(o.origin) },
  { kind: "item", label: "Copy address", icon: Copy, onSelect: () => void ops.copy(o.origin, "the address") },
  sep,
  { kind: "item", label: "Cut off…", icon: ShieldOff, danger: true, onSelect: () => void ops.cutOff(o) },
];
