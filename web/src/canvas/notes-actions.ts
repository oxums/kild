// Note actions (canvas.addNote, note.*): the palette lists them, shortcuts run
// them, and noteMenu() renders them as the note's context menu, so every path
// does the same thing. Notes act on the canvas's selected notes.
import { Copy, CopyPlus, createLucideIcon, Palette, Pencil, StickyNote, Trash2, type LucideIcon } from "lucide-react";
import { actionItem, registerActions, type Action, type ActionCtx } from "@/actions/registry";
import { toast } from "@/ui/toast";
import type { MenuEntry } from "@/ui/menu-types";
import { canvasHandle } from "./handle";
import { NOTE_COLORS, type NoteColor } from "./notes-api";
import { addNote, deleteNotes, duplicateNotes, noteOf, selectedNotes, startNoteEdit, updateNote } from "./notes";
import { getSetting } from "@/settings/store";

const env = (c: ActionCtx) => c.envId ?? canvasHandle.get()?.envId ?? "";
const notes = (c: ActionCtx) => (c.subject?.notes ? c.subject.notes.split(",") : selectedNotes());
const needCanvas = (c: ActionCtx) => (c.view !== "canvas" || !canvasHandle.get() ? "Open the canvas first" : false);
const needNotes = (c: ActionCtx) => needCanvas(c) || (notes(c).length ? false : "Select a note first");
const needOneNote = (c: ActionCtx) => needCanvas(c) || (notes(c).length === 1 ? false : notes(c).length ? "Select a single note" : "Select a note first");
const typing = () => {
  const el = document.activeElement as HTMLElement | null;
  return !!el && (el.isContentEditable || /^(INPUT|TEXTAREA|SELECT)$/.test(el.tagName));
};

const onCanvas = () => {
  const el = document.activeElement;
  return !el || el === document.body || !!el.closest(".k-canvas");
};

const COLOR_NAMES: Record<NoteColor, string> = { yellow: "Yellow", orange: "Orange", pink: "Pink", violet: "Violet", blue: "Blue", green: "Green", grey: "Grey" };
const swatches = new Map<string, LucideIcon>();
function swatch(c: NoteColor): LucideIcon {
  let s = swatches.get(c);
  if (!s) swatches.set(c, (s = createLucideIcon("note-swatch", [["rect", { key: "s", x: "4", y: "4", width: "16", height: "16", rx: "3", stroke: "none", style: { fill: `var(--color-note-${c})` } }]])));
  return s;
}

const plural = (c: ActionCtx, one: string, many: string) => (notes(c).length > 1 ? many.replace("#", String(notes(c).length)) : one);

const actions: Action[] = [
  {
    id: "canvas.addNote",
    title: "Add note",
    group: "Canvas",
    icon: StickyNote,
    shortcut: ["n"],
    keywords: ["sticky", "text", "label", "comment", "markdown", "annotate"],
    disabled: needCanvas,
    run: async (c) => {
      const h = canvasHandle.get();
      if (!h) return;
      // center() is where the canvas menu was opened, else the middle of the view; the note is centred on it.
      const at = h.center();
      const w = getSetting("ui.canvas.note.width");
      const hh = getSetting("ui.canvas.note.height");
      const n = await addNote(env(c), { x: Math.round(at.x - w / 2), y: Math.round(at.y - hh / 2) }, { edit: true });
      if (n) h.select([n.id]);
    },
  },
  {
    id: "note.edit",
    title: "Edit note",
    group: "Note",
    icon: Pencil,
    shortcut: ["enter"],
    when: () => false,
    // Enter belongs to whatever has focus (a button, a dialog) unless that is the canvas.
    disabled: (c) => needOneNote(c) || (typing() ? "Editing text" : false) || (onCanvas() ? false : "Focus is elsewhere"),
    run: (c) => startNoteEdit(notes(c)[0]!),
  },
  {
    id: "note.copyText",
    title: "Copy text",
    group: "Note",
    icon: Copy,
    disabled: needOneNote,
    run: (c) =>
      navigator.clipboard.writeText(noteOf(env(c), notes(c)[0]!)?.text ?? "").then(
        () => toast({ title: "Copied the note's Markdown", tone: "success" }),
        () => toast({ title: "Couldn't copy", description: "The browser refused clipboard access. Allow it for this site, or select the text while editing and copy it.", tone: "danger" }),
      ),
  },
  {
    id: "note.duplicate",
    title: (c) => plural(c, "Duplicate note", "Duplicate # notes"),
    group: "Note",
    icon: CopyPlus,
    disabled: needNotes,
    run: async (c) => {
      const ids = await duplicateNotes(env(c), notes(c));
      if (ids.length) canvasHandle.get()?.select(ids);
    },
  },
  ...NOTE_COLORS.map<Action>((col) => ({
    id: `note.color.${col}`,
    title: `Note colour: ${COLOR_NAMES[col].toLowerCase()}`,
    group: "Note",
    icon: swatch(col),
    keywords: ["colour", "color", "paint"],
    disabled: needNotes,
    run: (c) => notes(c).forEach((id) => updateNote(env(c), id, { color: col })),
  })),
  {
    id: "note.delete",
    title: (c) => plural(c, "Delete note", "Delete # notes"),
    group: "Note",
    icon: Trash2,
    shortcut: ["backspace"],
    danger: true,
    disabled: (c) => needNotes(c) || (typing() ? "Editing text" : false),
    run: (c) => deleteNotes(env(c), notes(c)),
  },
  { id: "note.delete.key", title: "Delete note", group: "Note", shortcut: ["delete"], when: () => false, disabled: (c) => needNotes(c) || (typing() ? "Editing text" : false), run: (c) => deleteNotes(env(c), notes(c)) },
  {
    id: "note.clearSelection",
    title: "Clear selection",
    group: "Note",
    shortcut: ["escape"],
    when: () => false,
    disabled: (c) => needNotes(c) || (typing() ? "Editing text" : false) || (document.querySelector('[role="dialog"], [role="alertdialog"], [role="menu"]') ? "A menu or dialog is open" : false),
    run: () => canvasHandle.get()?.select([]),
  },
];
registerActions(actions);

/** The note's context menu (several selected notes: acts on all of them). */
export function noteMenu(ids: string[]): MenuEntry[] {
  const over = { subject: { notes: ids.join(",") } };
  const envId = canvasHandle.get()?.envId ?? "";
  const colours = new Set(ids.map((id) => noteOf(envId, id)?.color));
  return [
    ...(ids.length === 1
      ? [{ kind: "item", label: "Edit", icon: Pencil, shortcut: ["enter"], onSelect: () => startNoteEdit(ids[0]!) } satisfies MenuEntry, actionItem("note.copyText", over)]
      : []),
    actionItem("note.duplicate", over),
    {
      kind: "submenu",
      label: "Colour",
      icon: Palette,
      items: NOTE_COLORS.map((col) => ({ ...actionItem(`note.color.${col}`, over, COLOR_NAMES[col]), checked: colours.size === 1 && colours.has(col) }) as MenuEntry),
    },
    { kind: "separator" },
    actionItem("canvas.addNote", undefined, "Add another note"),
    actionItem("canvas.export"),
    { kind: "separator" },
    actionItem("note.delete", over),
  ];
}
