// File tab actions (file.*, D46 menu: Edit, Change path, Copy content,
// Download, Detach, Delete). Registered once at import; the file tab's
// context menu, the palette and the tab's own keys run them, so every surface
// does the same thing. Targets: one file id (its tab's data-select-id).
import { Copy, Download, FileCode, FileDown, FolderInput, Share2, Trash2, Unlink } from "lucide-react";
import { registerActions, type ActionCtx } from "@/actions/registry";
import { canvasHandle } from "@/canvas/handle";
import { cannotShare, cannotUnshare } from "./logic";
import { cannotRead, copyContent, deleteFile, detachFile, downloadFile, fileOf, openFile, shareFile, sharedFiles, unshareFile } from "./ops";
import { requestFileFocus } from "./store";

const env = (c: ActionCtx) => c.envId ?? canvasHandle.get()?.envId ?? "";
const file = (c: ActionCtx) => (c.targets.length === 1 ? fileOf(env(c), c.targets[0]!) : undefined);
const needFile = (c: ActionCtx) => (file(c) ? false : "Select a mounted file first");

function focusFile(c: ActionCtx, what: "path" | "editor") {
  const id = c.targets[0]!;
  requestFileFocus(id, what);
  openFile(id);
}

registerActions([
  { id: "file.open", title: "Open file", group: "File", icon: FileCode, when: () => false, disabled: needFile, run: (c) => openFile(c.targets[0]!) },
  {
    id: "file.edit",
    title: "Edit",
    group: "File",
    icon: FileCode,
    shortcut: ["enter"],
    keywords: ["config", "content", "mount"],
    disabled: (c) => needFile(c) || (file(c)?.file.binary ? "A binary file: upload a new one in the file panel" : false),
    run: (c) => focusFile(c, "editor"),
  },
  { id: "file.path", title: "Change path…", group: "File", icon: FolderInput, shortcut: ["f2"], keywords: ["move", "rename", "mount"], disabled: needFile, run: (c) => focusFile(c, "path") },
  {
    id: "file.copy",
    title: "Copy content",
    group: "File",
    icon: Copy,
    shortcut: ["mod", "c"],
    disabled: (c) => needFile(c) || cannotRead(file(c)?.file) || (file(c)?.file.binary ? "A binary file: download it instead" : false),
    run: (c) => copyContent(env(c), c.targets[0]!),
  },
  { id: "file.download", title: "Download", group: "File", icon: Download, shortcut: ["mod", "s"], disabled: (c) => needFile(c) || cannotRead(file(c)?.file), run: (c) => downloadFile(env(c), c.targets[0]!) },
  {
    id: "file.downloadRendered",
    title: "Download rendered",
    group: "File",
    icon: FileDown,
    keywords: ["template", "preview", "variables"],
    disabled: (c) => needFile(c) || (file(c)?.file.template ? false : "Not a template: Download gives the same file"),
    run: (c) => downloadFile(env(c), c.targets[0]!, true),
  },
  {
    // Make shared / Unshare (D46): one action, so the menu row stays put and only its label changes.
    id: "file.share",
    title: (c) => (file(c)?.file.source === "shared" ? "Unshare (own copy)" : "Make shared"),
    group: "File",
    icon: Share2,
    keywords: ["shared", "share", "unshare", "copy", "reuse", "environment"],
    disabled: (c) => {
      const a = file(c);
      if (!a) return "Select a mounted file first";
      return a.file.source === "shared" ? cannotUnshare(sharedFiles(env(c)).find((s) => s.name === a.file.shared)) : cannotShare(a.file);
    },
    run: (c) => (file(c)?.file.source === "shared" ? unshareFile(env(c), c.targets[0]!) : shareFile(env(c), c.targets[0]!)),
  },
  {
    id: "file.detach",
    title: (c) => (file(c)?.file.source === "shared" ? "Unmount shared file" : "Detach"),
    group: "File",
    icon: Unlink,
    keywords: ["unmount", "remove", "shared"],
    disabled: needFile,
    run: (c) => detachFile(env(c), c.targets[0]!),
  },
  {
    id: "file.delete",
    title: (c) => (file(c)?.file.source === "shared" ? "Delete shared file…" : "Delete file"),
    group: "File",
    icon: Trash2,
    shortcut: ["backspace"],
    danger: true,
    disabled: needFile,
    run: (c) => deleteFile(env(c), c.targets[0]!),
  },
]);

/** The file actions a focused file tab answers to itself (so the canvas's own Enter, F2, ⌘C and Backspace don't act on it as a service). */
export const fileTabKeys = ["file.edit", "file.path", "file.copy", "file.download", "file.delete"];
