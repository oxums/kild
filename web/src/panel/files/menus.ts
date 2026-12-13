// Context menus for file mounts (docs/18-ui-design.md "Context menus"): the
// file tab's menu, and the service node's "Mount file" submenu (new empty
// file, upload, from a variable, a shared file). Built at open time, entries
// are the registered file.* actions or quick pickers over the same ops.
import { FileCode, FilePlus, Share2, Upload, Variable } from "lucide-react";
import { actionItem } from "@/actions/registry";
import { bytes } from "@/lib/format";
import type { MenuEntry } from "@/ui/menu-types";
import "./actions";
import { cannotMount, mountFile, pickAndMount, sharedFiles } from "./ops";
import { requestCompose, requestFileFocus } from "./store";
import { resourceOf } from "@/canvas/ops";
import { canvasHandle } from "@/canvas/handle";

const sep: MenuEntry = { kind: "separator" };

/** A file tab under a service (D46). */
export function fileMenu(id: string): MenuEntry[] {
  const t = { targets: [id] };
  return [
    actionItem("file.edit", t),
    actionItem("file.path", t),
    sep,
    actionItem("file.copy", t),
    actionItem("file.download", t),
    actionItem("file.downloadRendered", t),
    sep,
    actionItem("file.share", t),
    actionItem("file.detach", t),
    actionItem("file.delete", t),
  ];
}

/** Opens the service's Files tab with the "Mount a file" form on a source. */
export function composeIn(rid: string, source: "text" | "upload" | "variable" | "shared") {
  requestCompose(rid, source);
  canvasHandle.get()?.openResource(rid, "files");
}

/** "Mount file" on a service node: disabled with the reason at the limit. */
export function mountFileMenu(envId: string, rid: string): MenuEntry {
  const mounted = new Map((resourceOf(envId, rid)?.files ?? []).filter((f) => f.shared).map((f) => [f.shared!, f.path]));
  const shared = sharedFiles(envId);
  return {
    kind: "submenu",
    label: "Mount file",
    icon: FileCode,
    disabled: cannotMount(envId, rid),
    items: [
      {
        kind: "item",
        label: "New empty file",
        icon: FilePlus,
        onSelect: () =>
          void mountFile(envId, rid, { name: "untitled.conf", content: "" }).then((id) => {
            if (id) requestFileFocus(id, "path");
          }),
      },
      { kind: "item", label: "Upload…", icon: Upload, onSelect: () => pickAndMount(envId, rid) },
      { kind: "item", label: "From a variable…", icon: Variable, onSelect: () => composeIn(rid, "variable") },
      {
        kind: "submenu",
        label: "Shared file",
        icon: Share2,
        disabled: shared.length ? false : "No shared files in this environment yet: use Make shared on a file, or create one in Files",
        items: shared.map(
          (s): MenuEntry => ({
            kind: "item",
            label: `${s.name}${s.sealed ? " · secret" : s.binary ? ` · ${bytes(s.sizeBytes)}` : ""}`,
            disabled: mounted.has(s.name) ? `Already mounted at ${mounted.get(s.name)}` : false,
            onSelect: () => void mountFile(envId, rid, { name: s.name, shared: s.name }),
          }),
        ),
      },
      sep,
      { kind: "item", label: "Files tab…", icon: FileCode, onSelect: () => composeIn(rid, "text") },
    ],
  };
}
