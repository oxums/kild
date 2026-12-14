// canvas.export: opens the Export architecture dialog (ExportDialog.tsx),
// from the palette, the canvas and note menus, and ⇧⌘E.
import { Share2 } from "lucide-react";
import { useSyncExternalStore } from "react";
import { registerActions } from "@/actions/registry";
import { canvasHandle } from "./handle";

let open = false;
const ls = new Set<() => void>();
export const setExportOpen = (v: boolean) => {
  open = v;
  ls.forEach((f) => f());
};
export const useExportOpen = () =>
  useSyncExternalStore(
    (f) => {
      ls.add(f);
      return () => void ls.delete(f);
    },
    () => open,
  );

registerActions([
  {
    id: "canvas.export",
    title: "Export architecture…",
    group: "Canvas",
    icon: Share2,
    shortcut: ["mod", "shift", "e"],
    keywords: ["diagram", "image", "png", "svg", "mermaid", "json", "download", "share", "picture"],
    disabled: (c) => (c.view !== "canvas" || !canvasHandle.get() ? "Open the canvas first" : false),
    run: () => setExportOpen(true),
  },
]);
