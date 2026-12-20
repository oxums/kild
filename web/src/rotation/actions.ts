// Rotation actions for the palette, menus and buttons (registered from
// shell/actions.ts). Subject: envId, the owner (resourceId, or owner
// "shared") and the variable name. rotationMenu adds them to a sealed
// variable row's context menu.
import { Asterisk, CalendarClock, History, RotateCw } from "lucide-react";
import { actionItem, registerActions, type ActionCtx } from "@/actions/registry";
import { resourceOf } from "@/canvas/ops";
import { copy } from "@/panel/ops";
import type { MenuEntry } from "@/ui/menu-types";
import { secretOf, secretsLoaded } from "./api";
import { isActive, referenceOf } from "./logic";
import { openRotation, type RotationView } from "./store";

function target(c: ActionCtx) {
  const s = c.subject ?? {};
  const envId = s.envId ?? c.envId;
  const owner = s.owner ?? s.resourceId ?? "";
  const name = s.name ?? "";
  const view = envId ? secretOf(envId, owner, name) : undefined;
  const ownerName = view?.ownerName ?? (owner === "shared" ? "shared" : ((envId && resourceOf(envId, owner)?.name) || owner));
  return { envId, owner, name, ownerName, view };
}

/** A reason the variable can't rotate yet, or false. Unknown while the list loads: the dialog says. */
function notRotatable(c: ActionCtx): string | false {
  const t = target(c);
  if (!t.envId) return "Open an environment first";
  if (c.subject?.staged === "create") return "Apply the new variable first: only applied values rotate";
  if (!t.view && secretsLoaded(t.envId)) return "Only applied, sealed variables rotate: seal it and apply first";
  return false;
}

const open = (view: RotationView) => (c: ActionCtx) => {
  const t = target(c);
  if (t.envId && t.name) openRotation({ view, envId: t.envId, owner: t.owner, ownerName: t.ownerName, name: t.name });
};

const has = (c: ActionCtx) => !!c.subject?.name;

registerActions([
  {
    id: "rotation.rotate",
    title: (c) => (isActive(target(c).view?.active) ? "Rotation progress…" : "Rotate now…"),
    group: "Variable",
    icon: RotateCw,
    keywords: ["rotate", "rotation", "secret", "password", "new value", "regenerate", "roll"],
    when: has,
    disabled: notRotatable,
    run: open("rotate"),
  },
  {
    id: "rotation.schedule",
    title: (c) => (target(c).view?.rotation?.everyDays ? "Rotation schedule…" : "Schedule rotation…"),
    group: "Variable",
    icon: CalendarClock,
    keywords: ["rotate", "rotation", "schedule", "every", "days", "automatic", "hook", "database"],
    when: has,
    disabled: notRotatable,
    run: open("schedule"),
  },
  {
    id: "rotation.history",
    title: "Rotation history",
    group: "Variable",
    icon: History,
    keywords: ["rotation", "history", "runs", "log"],
    when: has,
    disabled: notRotatable,
    run: open("history"),
  },
  {
    id: "rotation.reference",
    title: "Copy reference for other services",
    group: "Variable",
    icon: Asterisk,
    keywords: ["reference", "copy", "shared", "${{"],
    when: has,
    run: (c) => {
      const t = target(c);
      return copy(referenceOf(t.owner, t.ownerName, t.name), "reference");
    },
  },
]);

/** The rotation entries of a sealed variable's row. */
export function rotationMenu(subject: Record<string, string>): MenuEntry[] {
  const t = { subject };
  return [
    { kind: "separator" },
    actionItem("rotation.rotate", t),
    actionItem("rotation.schedule", t),
    actionItem("rotation.history", t),
    actionItem("rotation.reference", t),
  ];
}
