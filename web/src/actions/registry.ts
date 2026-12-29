// ONE ACTION MODEL (docs/12-ui-ux.md principle 2). Every command — palette,
// context menus, keyboard shortcuts, buttons — is an Action registered here and
// run through runAction, so all surfaces behave the same.
import type { LucideIcon } from "lucide-react";
import { getAppContext, type AppContext } from "@/app/context";
import { bindingOf } from "@/lib/binding";
import type { SettingKey } from "@/settings/defs.gen";
import { useSettingReader, type getSetting } from "@/settings/store";
import type { MenuEntry } from "@/ui/menu-types";

export interface ActionCtx extends AppContext {
  /** Resources the action targets (a right-clicked node overrides the selection). */
  targets: string[];
  /** Extra subject for surface-specific actions (a deployment id, a variable name, a wire). */
  subject?: Record<string, string>;
}

export interface Action {
  id: string; // "service.redeploy"
  title: string | ((c: ActionCtx) => string);
  group: string; // palette heading: "Service", "Canvas", "Navigate", "View"
  icon?: LucideIcon;
  /** Key combo, e.g. ["mod", "k"], ["shift", "r"], ["?"]. "mod" is ⌘ on Mac, Ctrl elsewhere. */
  shortcut?: string[];
  /** Further shortcuts for the same action: fixed ones, or the settings that hold them. */
  also?: readonly (string[] | SettingKey)[];
  keywords?: string[];
  /** Shown in the palette only when true (default: always). */
  when?: (c: ActionCtx) => boolean;
  /** A reason string disables the action and is shown next to it. */
  disabled?: (c: ActionCtx) => string | false;
  danger?: boolean;
  /** Opens and closes the same thing: a key held down does it once. */
  toggle?: boolean;
  run: (c: ActionCtx) => void | Promise<unknown>;
}

const actions = new Map<string, Action>();

export function registerAction(a: Action) {
  actions.set(a.id, a);
}

export function registerActions(list: Action[]) {
  for (const a of list) registerAction(a);
}

export function getAction(id: string) {
  return actions.get(id);
}

export function allActions(): Action[] {
  return [...actions.values()];
}

export function actionCtx(over?: Partial<ActionCtx>): ActionCtx {
  const app = getAppContext();
  return { ...app, targets: app.selection, ...over };
}

export function actionTitle(a: Action, c: ActionCtx) {
  return typeof a.title === "function" ? a.title(c) : a.title;
}

/** Every shortcut of an action, the main one first. In render pass `get` from useSettingReader (or useShortcuts). */
export function shortcutsOf(a: Action, get?: typeof getSetting): string[][] {
  return [a.shortcut, ...(a.also ?? []).map((s) => (typeof s === "string" ? bindingOf(s, get) : s))].filter((s) => s !== undefined);
}

/** An action's shortcuts for its tooltip; they follow the settings live. */
export function useShortcuts(id: string): string[][] {
  const get = useSettingReader();
  const a = actions.get(id);
  return a ? shortcutsOf(a, get) : [];
}

export function runAction(id: string, over?: Partial<ActionCtx>) {
  const a = actions.get(id);
  if (!a) throw new Error(`unknown action ${id}`);
  const c = actionCtx(over);
  if (a.disabled?.(c)) return;
  return a.run(c);
}

/** A context-menu entry for an action, disabled with its reason when unavailable. */
export function actionItem(id: string, over?: Partial<ActionCtx>, label?: string): MenuEntry {
  const a = actions.get(id);
  if (!a) return { kind: "item", label: label ?? id, disabled: "Not available", onSelect: () => {} };
  const c = actionCtx(over);
  return {
    kind: "item",
    id,
    label: label ?? actionTitle(a, c),
    icon: a.icon,
    shortcut: a.shortcut,
    danger: a.danger,
    disabled: a.disabled?.(c) || false,
    onSelect: () => void a.run(c),
  };
}
