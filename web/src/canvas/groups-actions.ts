// Group actions (canvas.addGroup, service.group, group.*; D152): the palette
// lists them, shortcuts run them, and groupMenu() renders them as a group's
// context menu. Group actions act on the right-clicked group, else the group
// last clicked.
import { createLucideIcon, Group as GroupIcon, Palette, Pencil, Scan, Shrink, Smile, Trash2, Ungroup, type LucideIcon } from "lucide-react";
import { actionItem, registerActions, type Action, type ActionCtx } from "@/actions/registry";
import { bindingOf } from "@/lib/binding";
import { getSetting } from "@/settings/store";
import type { MenuEntry } from "@/ui/menu-types";
import { canvasHandle } from "./handle";
import type { Rect } from "./engine/math";
import { carried, fitAround } from "./groups-geom";
import { addGroup, boxesOf, boxesStep, colorOf, deleteGroup, groupOf, groupPalette, groupsOf, iconGroup, moveGroups, renamingGroup, selectedGroup, updateGroup } from "./groups";
import { pushUndo } from "@/lib/undo";

const env = (c: ActionCtx) => c.envId ?? canvasHandle.get()?.envId ?? "";
const gid = (c: ActionCtx) => c.subject?.group ?? selectedGroup.get() ?? "";
const needCanvas = (c: ActionCtx) => (c.view !== "canvas" || !canvasHandle.get() ? "Open the canvas first" : false);
const needGroup = (c: ActionCtx) => needCanvas(c) || (groupOf(env(c), gid(c)) ? false : "Click a group first");
const typing = () => {
  const el = document.activeElement as HTMLElement | null;
  return !!el && (el.isContentEditable || /^(INPUT|TEXTAREA|SELECT)$/.test(el.tagName));
};
const menuOpen = () => !!document.querySelector('[role="dialog"], [role="alertdialog"], [role="menu"]');

/** The cards (services, notes) among the targets, with their rects on the canvas. */
const cardRects = (c: ActionCtx) => {
  const want = new Set(c.targets);
  return (canvasHandle.get()?.cards() ?? []).filter((x) => want.has(x.id));
};
/** The cards inside a group (and inside the groups within it). */
const membersOf = (envId: string, id: string) => {
  const g = groupOf(envId, id);
  return g ? carried(g, canvasHandle.get()?.cards() ?? [], groupsOf(envId)).cards : [];
};
/** What a group has to reach around: its cards, and the groups inside it with their room. */
const contentsOf = (envId: string, id: string): Rect[] => boxesOf(envId).find((b) => b.id === id)?.contents.rects ?? [];

const swatches = new Map<string, LucideIcon>();
function swatch(hex: string): LucideIcon {
  let s = swatches.get(hex);
  if (!s) swatches.set(hex, (s = createLucideIcon("group-swatch", [["rect", { key: "s", x: "4", y: "4", width: "16", height: "16", rx: "4", stroke: "none", style: { fill: hex } }]])));
  return s;
}

const actions: Action[] = [
  {
    id: "canvas.addGroup",
    title: "New group",
    group: "Canvas",
    icon: GroupIcon,
    keywords: ["section", "frame", "box", "area", "organise", "organize"],
    disabled: needCanvas,
    run: async (c) => {
      const h = canvasHandle.get();
      if (!h) return;
      // center() is where the canvas menu was opened, else the middle of the view; the box is centred on it.
      const at = h.center();
      const w = getSetting("ui.canvas.group.width");
      const hh = getSetting("ui.canvas.group.height");
      h.select([]);
      await addGroup(env(c), { x: Math.round(at.x - w / 2), y: Math.round(at.y - hh / 2), w, h: hh }, { rename: true });
    },
  },
  {
    id: "service.group",
    title: "Group selection",
    group: "Canvas",
    icon: GroupIcon,
    keywords: ["section", "frame", "box", "together"],
    get shortcut() {
      return bindingOf("ui.canvas.keys.group");
    },
    disabled: (c) => needCanvas(c) || (cardRects(c).length ? false : "Select cards first") || (typing() ? "Editing text" : false),
    run: async (c) => {
      const cards = cardRects(c);
      const ids = new Set(cards.map((x) => x.id));
      const drawn = boxesOf(env(c));
      // Groups that are selected with all their cards go inside with their frame.
      const whole = drawn.filter((g) => g.contents.count && carried(g, canvasHandle.get()?.cards() ?? [], drawn).cards.every((id) => ids.has(id)));
      const box = fitAround(
        [...cards.map((x) => x.rect), ...whole],
        getSetting("ui.canvas.group.padding"),
        getSetting("ui.canvas.group.header_height"),
      );
      if (!box) return;
      moveGroups(env(c), boxesStep(env(c), {}, drawn).after);
      canvasHandle.get()?.select([]);
      await addGroup(env(c), box, { rename: true });
    },
  },
  {
    id: "group.rename",
    title: "Rename group",
    group: "Group",
    icon: Pencil,
    disabled: needGroup,
    run: (c) => renamingGroup.set(gid(c)),
  },
  {
    id: "group.changeIcon",
    title: "Change group icon…",
    group: "Group",
    icon: Smile,
    disabled: needGroup,
    // After the menu closes, so the popover isn't dismissed by the menu's own focus return.
    run: (c) => void setTimeout(() => iconGroup.set(gid(c)), 0),
  },
  {
    id: "group.nextColor",
    title: "Next group colour",
    group: "Group",
    icon: Palette,
    keywords: ["colour", "color", "paint"],
    disabled: needGroup,
    run: (c) => {
      const pal = groupPalette();
      const g = groupOf(env(c), gid(c));
      if (!g || !pal.length) return;
      const i = pal.findIndex((p) => p.color.toLowerCase() === colorOf(g).toLowerCase());
      updateGroup(env(c), g.id, { color: pal[(i + 1) % pal.length]!.color }, "Recoloured a group");
    },
  },
  {
    id: "group.fit",
    title: "Fit group to its cards",
    group: "Group",
    icon: Shrink,
    keywords: ["resize", "tidy", "shrink", "wrap"],
    disabled: (c) => needGroup(c) || (contentsOf(env(c), gid(c)).length ? false : "The group has no cards"),
    run: (c) => {
      const envId = env(c);
      const g = groupOf(envId, gid(c));
      const box = fitAround(contentsOf(envId, gid(c)), getSetting("ui.canvas.group.padding"), getSetting("ui.canvas.group.header_height"));
      if (!g || !box) return;
      const { before, after } = boxesStep(envId, { [g.id]: box });
      moveGroups(envId, after);
      pushUndo({ label: "Fitted a group", undo: () => moveGroups(envId, before), redo: () => moveGroups(envId, after) });
    },
  },
  {
    id: "group.selectCards",
    title: "Select the group's cards",
    group: "Group",
    icon: Scan,
    disabled: (c) => needGroup(c) || (membersOf(env(c), gid(c)).length ? false : "The group has no cards"),
    run: (c) => canvasHandle.get()?.select(membersOf(env(c), gid(c))),
  },
  {
    id: "group.ungroup",
    title: "Ungroup",
    group: "Group",
    icon: Ungroup,
    get shortcut() {
      return bindingOf("ui.canvas.keys.ungroup");
    },
    disabled: (c) => needGroup(c) || (typing() ? "Editing text" : false),
    run: (c) => {
      // Like Figma: the box goes, its cards stay and are selected.
      const ids = membersOf(env(c), gid(c));
      void deleteGroup(env(c), gid(c), "Ungrouped");
      canvasHandle.get()?.select(ids);
    },
  },
  {
    id: "group.delete",
    title: "Delete group",
    group: "Group",
    icon: Trash2,
    shortcut: ["backspace"],
    // Only the box goes and it can be undone: no confirmation (its cards are never touched).
    disabled: (c) => needGroup(c) || (c.targets.length ? "Cards are selected" : false) || (typing() ? "Editing text" : false) || (menuOpen() ? "A menu or dialog is open" : false),
    run: (c) => deleteGroup(env(c), gid(c)),
  },
  {
    id: "group.delete.key",
    title: "Delete group",
    group: "Group",
    shortcut: ["delete"],
    when: () => false,
    disabled: (c) => needGroup(c) || (c.targets.length ? "Cards are selected" : false) || (typing() ? "Editing text" : false) || (menuOpen() ? "A menu or dialog is open" : false),
    run: (c) => deleteGroup(env(c), gid(c)),
  },
];
registerActions(actions);

/** A group's context menu. */
export function groupMenu(envId: string, id: string): MenuEntry[] {
  const over = { subject: { group: id } };
  const cur = colorOf(groupOf(envId, id)).toLowerCase();
  const n = membersOf(envId, id).length;
  return [
    { kind: "label", label: n === 1 ? "1 card" : `${n} cards` },
    actionItem("group.rename", over, "Rename"),
    actionItem("group.changeIcon", over, "Change icon…"),
    {
      kind: "submenu",
      label: "Colour",
      icon: Palette,
      items: groupPalette().map((p): MenuEntry => ({
        kind: "item",
        label: p.name,
        icon: swatch(p.color),
        checked: p.color.toLowerCase() === cur,
        onSelect: () => updateGroup(envId, id, { color: p.color }, "Recoloured a group"),
      })),
    },
    { kind: "separator" },
    actionItem("group.fit", over, "Fit to cards"),
    actionItem("group.selectCards", over, "Select cards"),
    actionItem("canvas.addGroup", undefined, "New group"),
    { kind: "separator" },
    actionItem("group.ungroup", over),
    actionItem("group.delete", { ...over, targets: [] }),
  ];
}
