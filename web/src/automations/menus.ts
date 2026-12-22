// The context menu of an automation and of a run, the same entries as their "…"
// buttons: the fastest first, what deletes last. What cannot be done now stays
// in place with the reason, so nothing jumps.
import { ArrowUpRight, Copy, CopyPlus, GitPullRequest, History, PanelRightOpen, Pause, Pencil, Play, Power, Square, Trash2 } from "lucide-react";
import type { MenuEntry } from "@/ui/menu-types";
import type { Automation, AutomationRun } from "./api";
import { linkKind, over } from "./logic";
import * as ops from "./ops";

/** What only the page can do: its sheets. */
export interface PageActions {
  open(a: Automation, run?: string): void;
  edit(a: Automation): void;
}

const sep: MenuEntry = { kind: "separator" };

export function automationMenu(a: Automation, page: PageActions): MenuEntry[] {
  const last = a.recent.at(-1);
  return [
    { kind: "item", label: "Run now", icon: Play, disabled: a.waitingRun ? "One runs and one waits already" : false, onSelect: () => void ops.runNow(a) },
    a.enabled
      ? { kind: "item", label: "Pause", icon: Pause, onSelect: () => void ops.setEnabled(a, false) }
      : { kind: "item", label: "Turn on", icon: Power, onSelect: () => void ops.setEnabled(a, true) },
    sep,
    { kind: "item", label: "Open", icon: PanelRightOpen, onSelect: () => page.open(a) },
    { kind: "item", label: "Open last run", icon: History, disabled: last ? false : "It has not run yet", onSelect: () => page.open(a, last!.id) },
    { kind: "item", label: "Edit…", icon: Pencil, onSelect: () => page.edit(a) },
    { kind: "item", label: "Duplicate", icon: CopyPlus, onSelect: () => void ops.duplicate(a) },
    { kind: "item", label: "Copy id", icon: Copy, onSelect: () => void ops.copy(a.id, "the id") },
    sep,
    { kind: "item", label: "Delete…", icon: Trash2, danger: true, onSelect: () => void ops.remove(a) },
  ];
}

export function runMenu(r: AutomationRun, open: (id: string) => void): MenuEntry[] {
  return [
    { kind: "item", label: "Open", icon: PanelRightOpen, onSelect: () => open(r.id) },
    { kind: "item", label: "Open pull request", icon: GitPullRequest, disabled: r.pullRequest ? false : "It opened none", onSelect: () => ops.openLink(r.pullRequest!.url) },
    { kind: "item", label: "Open what started it", icon: ArrowUpRight, disabled: linkKind(r.cause.link) ? false : "It has no page of its own", onSelect: () => ops.openLink(r.cause.link!) },
    { kind: "item", label: "Copy id", icon: Copy, onSelect: () => void ops.copy(r.id, "the id") },
    sep,
    { kind: "item", label: r.state === "waiting" ? "Take off the queue" : "Stop…", icon: Square, danger: true, disabled: over(r.state) ? "It is over" : r.state === "held" ? "Open it to drop its change" : false, onSelect: () => void ops.cancelRun(r) },
  ];
}
