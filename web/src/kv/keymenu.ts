// The fast actions on one key: its row's context menu, its "…" button and
// the row's keyboard shortcuts all use these, so every way in does the same.
// With several keys selected and the row among them, the bulk ones lead.
import { CalendarClock, Clock, Copy, InfinityIcon as Forever, KeyRound, Pencil, Trash2 } from "lucide-react";
import { bindingOf } from "@/lib/binding";
import { getSetting } from "@/settings/store";
import type { MenuEntry } from "@/ui/menu-types";
import { durationLabel, parsePresets } from "./logic";
import { copyKey, copyValue, deleteKeys, expireKey } from "./ops";
import { openKVDialog, openKVEditor } from "./store";
import type { KVKey } from "./types";

export const shortcutOf = {
  edit: () => bindingOf("ui.kv.shortcut.edit"),
  delete: () => bindingOf("ui.kv.shortcut.delete"),
  copyKey: () => bindingOf("ui.kv.shortcut.copy_key"),
  copyValue: () => bindingOf("ui.kv.shortcut.copy_value"),
  expire: () => bindingOf("ui.kv.shortcut.expire"),
};

/** The Set expiry submenu: the presets (ui.kv.expire_presets), Custom… and Never. */
export function expireMenu(envId: string, kvId: string, k: Pick<KVKey, "key" | "ns" | "expiresAt">): MenuEntry {
  return {
    kind: "submenu",
    label: "Set expiry",
    icon: Clock,
    items: [
      ...parsePresets(getSetting("ui.kv.expire_presets")).map((ms): MenuEntry => ({ kind: "item", label: `In ${durationLabel(ms)}`, onSelect: () => void expireKey(envId, kvId, k.ns, k.key, ms) })),
      { kind: "item", label: "Custom…", icon: CalendarClock, shortcut: shortcutOf.expire(), onSelect: () => openKVDialog({ kind: "expire", kvId, ns: k.ns, key: k.key, expiresAt: k.expiresAt }) },
      { kind: "separator" },
      { kind: "item", label: "Never", icon: Forever, disabled: k.expiresAt ? false : "It never expires already", onSelect: () => void expireKey(envId, kvId, k.ns, k.key, 0) },
    ],
  };
}

export function keyMenu(envId: string, kvId: string, k: KVKey, bulk: string[] | null, onDeleted?: () => void): MenuEntry[] {
  return [
    ...(bulk
      ? ([
          { kind: "label", label: `${bulk.length} selected` },
          { kind: "item", label: `Copy ${bulk.length} keys`, icon: Copy, onSelect: () => navigator.clipboard.writeText(bulk.join("\n")) },
          { kind: "item", label: `Delete ${bulk.length} keys…`, icon: Trash2, danger: true, onSelect: () => void deleteKeys(envId, kvId, k.ns, bulk).then((ok) => ok && onDeleted?.()) },
          { kind: "separator" },
        ] satisfies MenuEntry[])
      : []),
    { kind: "item", label: "Edit", icon: Pencil, shortcut: shortcutOf.edit(), onSelect: () => openKVEditor({ kvId, ns: k.ns, key: k.key }) },
    { kind: "item", label: "Copy key", icon: KeyRound, shortcut: shortcutOf.copyKey(), onSelect: () => copyKey(k.key) },
    { kind: "item", label: "Copy value", icon: Copy, shortcut: shortcutOf.copyValue(), disabled: k.size ? false : "The value is empty", onSelect: () => void copyValue(kvId, k.ns, k.key) },
    expireMenu(envId, kvId, k),
    { kind: "separator" },
    { kind: "item", label: "Delete…", icon: Trash2, danger: true, shortcut: shortcutOf.delete(), onSelect: () => void deleteKeys(envId, kvId, k.ns, [k.key], k.version).then((ok) => ok && onDeleted?.()) },
  ];
}
