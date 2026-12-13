// A mounted file's footer tab under its service card (docs/18-ui-design.md
// "Single-file attach", D46): file icon and name on the left, size on the
// right in JetBrains Mono, and a reserved ↻ slot for live reload (P2b, always
// off) so turning it on later never shifts the row. Selectable on its own
// (own ring, own menu, own panel); while focused it answers its own keys so
// the canvas's service shortcuts never act on a file.
import { FileCode, FileLock, FileUp, RotateCw, Share2, Variable } from "lucide-react";
import { useState, type DragEvent, type KeyboardEvent } from "react";
import { getAction, runAction, actionCtx } from "@/actions/registry";
import type { FileView } from "@/api/types";
import { canvasHandle } from "@/canvas/handle";
import { useStoreValue, type CanvasStore } from "@/canvas/engine/store";
import { bytes } from "@/lib/format";
import { matchesChord } from "@/shell/hotkeys";
import { openContextMenu } from "@/ui/context-menu";
import { toast } from "@/ui/toast";
import { fileTabKeys } from "./actions";
import { fileMenu } from "./menus";
import { mountUpload } from "./ops";

const icons = { text: FileCode, upload: FileUp, variable: Variable, shared: Share2 } as const;

/** What the size column says: the size, or why there is none. */
export const fileSizeLabel = (f: FileView) => (f.sealed ? "secret" : f.source === "variable" ? "var" : bytes(f.sizeBytes));

export function FileTab({ store, file, height, last }: { store: CanvasStore; file: FileView; height: number; last: boolean }) {
  const selected = useStoreValue(store, `sel:${file.id}`, () => store.selected.has(file.id));
  const Icon = file.sealed ? FileLock : icons[file.source];
  const select = () => {
    if (!store.selected.has(file.id) || store.selected.size > 1) canvasHandle.get()?.select([file.id]);
  };
  const onKeyDown = (e: KeyboardEvent) => {
    const c = actionCtx({ targets: [file.id] });
    for (const id of fileTabKeys) {
      const a = getAction(id);
      if (!a?.shortcut || !matchesChord(e.nativeEvent, a.shortcut)) continue;
      e.preventDefault();
      e.stopPropagation();
      if (!a.disabled?.(c)) void runAction(id, { targets: [file.id] });
      else if (id === "file.edit") canvasHandle.get()?.openResource(file.id);
      return;
    }
    if (e.key === " ") {
      e.preventDefault();
      e.stopPropagation();
      canvasHandle.get()?.openResource(file.id);
    }
  };
  const what = file.source === "shared" ? `shared file ${file.shared}` : file.source === "variable" ? `the variable ${file.variable}` : file.sealed ? "secret" : bytes(file.sizeBytes);
  return (
    // A tab inside the card's role=button: Enter and Space open it; the card keeps the arrow-key focus model.
    <div
      // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role
      role="button"
      tabIndex={0}
      aria-pressed={selected}
      aria-label={`File ${file.name}, ${what}, mounted at ${file.path}`}
      data-select-id={file.id}
      data-selected={selected || undefined}
      data-last={last || undefined}
      className="k-tab flex items-center gap-2 px-3.5 font-mono text-2xs"
      style={{ height }}
      title={`${file.path}${file.template ? " · template" : ""}${file.source === "shared" ? ` · shared file ${file.shared}` : ""}`}
      onKeyDown={onKeyDown}
      onContextMenu={(e) => {
        e.stopPropagation();
        select();
        openContextMenu(e, fileMenu(file.id));
      }}
    >
      <Icon size={11} strokeWidth={1.9} aria-hidden className="shrink-0 text-fg-subtle" />
      <span className="min-w-0 flex-1 truncate text-fg-subtle">{file.name}</span>
      <span className="shrink-0 tabular text-fg-subtle">{fileSizeLabel(file)}</span>
      {/* Live reload (P2b): the slot is kept so the row never reflows when it lands. */}
      <RotateCw size={9} aria-hidden className="shrink-0 opacity-0" />
    </div>
  );
}

const hasFiles = (e: DragEvent) => e.dataTransfer.types.includes("Files");

/** Drop files from the desktop onto a service card to mount them (each at /config/<name>). Folders are refused with where to drop them. */
export function useFileDrop(envId: string, rid: string, enabled: boolean) {
  const [depth, setDepth] = useState(0);
  if (!enabled) return { over: false, props: {} };
  return {
    over: depth > 0,
    props: {
      onDragEnter: (e: DragEvent) => hasFiles(e) && setDepth((n) => n + 1),
      onDragLeave: (e: DragEvent) => hasFiles(e) && setDepth((n) => Math.max(0, n - 1)),
      onDragOver: (e: DragEvent) => {
        if (!hasFiles(e)) return;
        e.preventDefault();
        e.dataTransfer.dropEffect = "copy";
      },
      onDrop: async (e: DragEvent) => {
        if (!hasFiles(e)) return;
        e.preventDefault();
        e.stopPropagation();
        setDepth(0);
        const items = [...e.dataTransfer.items].filter((i) => i.kind === "file");
        if (items.some((i) => i.webkitGetAsEntry()?.isDirectory))
          return void toast({ title: "Drop single files to mount them", description: "That is a folder. To deploy a folder, drop it on the service's Deployments tab.", tone: "danger" });
        const files = items.map((i) => i.getAsFile()).filter((f): f is File => !!f);
        for (const f of files) await mountUpload(envId, rid, f);
      },
    },
  };
}
