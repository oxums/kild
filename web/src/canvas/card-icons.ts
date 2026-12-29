// The security shield and the right-sizing gauge of the service cards (D451):
// their own menus hide them, for one service or for all, and the service's menu,
// the palette and Settings bring them back. Kept in your settings
// (ui.canvas.icons.*), so every device agrees. Only the icon goes: the findings
// stay in the Security tab and the suggestions in Metrics.
import { EyeOff, Gauge, Layers, ShieldAlert } from "lucide-react";
import { actionItem, registerActions, type ActionCtx } from "@/actions/registry";
import { writeSetting } from "@/settings/screen-write";
import { getSetting, useSetting } from "@/settings/store";
import type { MenuEntry } from "@/ui/menu-types";
import { toast } from "@/ui/toast";
import * as ops from "./ops";

export type CardIcon = "security" | "sizing";
const NAME: Record<CardIcon, string> = { security: "Security icon", sizing: "Right-sizing icon" };

export const parseIds = (s: string) => s.split(",").map((x) => x.trim()).filter(Boolean);
/** The list with `id` in it or not; everything else keeps its place. */
export function withId(list: string, id: string, on: boolean): string {
  const rest = parseIds(list).filter((x) => x !== id);
  return (on ? [...rest, id] : rest).join(",");
}

const shown = (all: boolean, hidden: string, id: string) => all && !parseIds(hidden).includes(id);
const isShown = (icon: CardIcon, id: string) => shown(getSetting(`ui.canvas.icons.${icon}`), getSetting(`ui.canvas.icons.${icon}_hidden`), id);

export function useCardIcon(icon: CardIcon, id: string): boolean {
  return shown(useSetting(`ui.canvas.icons.${icon}`), useSetting(`ui.canvas.icons.${icon}_hidden`), id);
}

const writeAll = (icon: CardIcon, on: boolean) => writeSetting(`ui.canvas.icons.${icon}`, on);
// Read when it is written, so an undo never takes back what was hidden since.
// One after the other: the answer to an earlier write would take the later one out of the list again.
let writing: Promise<unknown> = Promise.resolve();
const writeOne = (icon: CardIcon, id: string, on: boolean) => {
  const next = writing.then(() => writeSetting(`ui.canvas.icons.${icon}_hidden`, withId(getSetting(`ui.canvas.icons.${icon}_hidden`), id, !on)));
  writing = next;
  return next;
};

async function hide(icon: CardIcon, id: string, all = false) {
  const set = (on: boolean) => (all ? writeAll(icon, on) : writeOne(icon, id, on));
  if (!(await set(false))) return;
  // The icon that had the keyboard is gone: its card takes over.
  const card = document.querySelector<HTMLElement>(`[data-node-id="${CSS.escape(id)}"]`);
  if (document.activeElement === document.body || card?.contains(document.activeElement)) card?.focus({ preventScroll: true });
  toast({ title: `${NAME[icon]} hidden${all ? " on all services" : ""}`, description: !all ? "Back with Card icons in the service's menu." : "Back with Card icons in a service's menu, or in Settings.", tone: "neutral", undo: () => set(true), redo: () => set(false) });
}

/** Back on this card, and on the others too when all of them were switched off. */
async function show(icon: CardIcon, id: string) {
  const all = getSetting(`ui.canvas.icons.${icon}`);
  if (!(await writeOne(icon, id, true)) || all) return;
  if (await writeAll(icon, true)) toast({ title: `${NAME[icon]}s are back`, tone: "neutral", undo: () => writeAll(icon, false), redo: () => writeAll(icon, true) });
}

/** The end of an icon's own menu. */
export const hideEntries = (icon: CardIcon, id: string): MenuEntry[] => [
  { kind: "separator" },
  { kind: "item", label: "Hide on this service", icon: EyeOff, onSelect: () => void hide(icon, id) },
  { kind: "item", label: "Hide on all services", icon: EyeOff, onSelect: () => void hide(icon, id, true) },
];

/** Service menu › Card icons. */
export const cardIconsMenu = (id: string): MenuEntry => ({
  kind: "submenu",
  label: "Card icons",
  icon: Layers,
  items: (["security", "sizing"] as const).map((icon) => ({ ...actionItem(`service.${icon}Icon`, { targets: [id] }, icon === "security" ? "Security" : "Right-sizing"), checked: isShown(icon, id) }) as MenuEntry),
});

const KINDS: Record<CardIcon, string[]> = { security: ["service", "database", "cron", "static", "function", "sandbox"], sizing: ["service", "database", "cron"] };
registerActions(
  (["security", "sizing"] as const).map((icon) => ({
    id: `service.${icon}Icon`,
    title: (c: ActionCtx) => `${c.targets.length === 1 && !isShown(icon, c.targets[0]!) ? "Show" : "Hide"} ${NAME[icon].toLowerCase()}`,
    group: "Service",
    icon: icon === "security" ? ShieldAlert : Gauge,
    keywords: icon === "security" ? ["shield", "vulnerabilities", "card", "canvas"] : ["gauge", "suggestion", "memory", "cpu", "card", "canvas"],
    disabled: (c: ActionCtx) => {
      if (c.targets.length !== 1) return c.targets.length ? "Select a single service" : "Select a service first";
      return KINDS[icon].includes(ops.resourceOf(c.envId ?? "", c.targets[0]!)?.kind ?? "") ? false : "Its card has no such icon";
    },
    run: (c: ActionCtx) => (isShown(icon, c.targets[0]!) ? hide : show)(icon, c.targets[0]!),
  })),
);
