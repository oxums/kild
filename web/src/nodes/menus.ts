// The context menu of a node, the same entries as its "more" button: the
// fastest first, what removes something last and on its own. What cannot be
// done now stays in place with the reason (never hidden, so nothing jumps).
import { Ban, CircleCheckBig, Copy, Gauge, ListChecks, PanelRightOpen, PauseCircle, Pencil, Replace, RotateCw, SlidersHorizontal, Stethoscope, Trash2, Truck, Undo2, Unplug } from "lucide-react";
import { router } from "@/app/router";
import type { MenuEntry } from "@/ui/menu-types";
import type { Node } from "./api";
import { away, cannotRemove, cannotUpdate } from "./logic";
import * as ops from "./ops";

/** What only the page can do: its sheets and dialogs. */
export interface PageActions {
  open(n: Node): void;
  rename(n: Node): void;
  replace(n: Node): void;
}

const sep: MenuEntry = { kind: "separator" };
/** Where other machines or people find it: how it connects, else its own first address. */
export const addressOf = (n: Node) => n.address ?? n.addresses?.[0] ?? "";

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
    sep,
    n.cordoned
      ? { kind: "item", label: "Allow new work", icon: CircleCheckBig, onSelect: () => void ops.setCordon(n, false) }
      : { kind: "item", label: "Stop new work", icon: Ban, onSelect: () => void ops.setCordon(n, true) },
    ...(drain && !drain.done
      ? [
          { kind: "item", label: "Cancel drain", icon: Undo2, onSelect: () => void ops.cancelDrain(n) } as MenuEntry,
          { kind: "item", label: "Pause the rest now…", icon: PauseCircle, disabled: away(n), onSelect: () => void ops.drainNode(n, true) } as MenuEntry,
        ]
      : [{ kind: "item", label: "Move work away…", icon: Truck, disabled: drain ? "Nothing runs there any more" : away(n), onSelect: () => void ops.drainNode(n) } as MenuEntry]),
    { kind: "item", label: n.updating ? "Updating…" : "Update", icon: RotateCw, disabled: cannotUpdate(n, all, serverVersion), onSelect: () => void ops.updateNode(n, serverVersion) },
    sep,
    { kind: "item", label: "Replace this machine…", icon: Replace, onSelect: () => a.replace(n) },
    { kind: "item", label: "Remove…", icon: Trash2, danger: true, disabled: cannotRemove(n), onSelect: () => void ops.removeNode(n) },
    // A machine somebody else controls may claim to delete its work forever. Without work, Remove is already enough.
    ...(!n.stale && n.work.length ? [{ kind: "item", label: "Remove without stopping its work…", icon: Unplug, danger: true, onSelect: () => void ops.removeNode(n, true) } as MenuEntry] : []),
  ];
}
