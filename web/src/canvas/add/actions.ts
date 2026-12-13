// Palette entries "New: <type>", one per Add type; each opens the picker on that type's form.
import { registerActions, type ActionCtx } from "@/actions/registry";
import { canvasHandle } from "../handle";
import { addTypes } from "./catalog";

const needCanvas = (c: ActionCtx) => (c.view !== "canvas" || !canvasHandle.get() ? "Open the canvas first" : false);

registerActions(
  addTypes.map((t) => ({
    id: `canvas.new.${t.id}`,
    title: `New: ${t.label}`,
    group: "New",
    icon: t.glyph,
    keywords: ["add", "create", ...t.keywords],
    disabled: (c: ActionCtx) => t.disabled || needCanvas(c),
    run: () => canvasHandle.get()?.openAdd(t.id),
  })),
);
