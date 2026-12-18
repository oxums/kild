// Open in VS Code (function.openEditor, D122): the palette, the canvas
// function menu and the Code tab's button all run this one action. Imported
// once by shell/actions.ts; keeps its imports light.
import { actionItem, registerActions, type ActionCtx } from "@/actions/registry";
import { brandIcon } from "@/canvas/NodeIcon";
import { resourceOf } from "@/canvas/ops";
import type { MenuEntry } from "@/ui/menu-types";
import { openFunctionEditor } from "./workcopy";

const fnOf = (c: ActionCtx) => (c.envId && c.targets.length === 1 ? resourceOf(c.envId, c.targets[0]!) : undefined);
const isFn = (c: ActionCtx) => fnOf(c)?.kind === "function";

/** The VS Code logo (svgl), wherever "Open in VS Code" appears. */
export const VSCodeIcon = brandIcon("vscode");

registerActions([
  {
    id: "function.openEditor",
    title: (c) => (isFn(c) ? `Open “${fnOf(c)!.name}” in VS Code` : "Open function in VS Code"),
    group: "Function",
    icon: VSCodeIcon,
    keywords: ["vscode", "visual studio code", "editor", "ide", "code", "edit", "function"],
    when: isFn,
    disabled: (c) => (!isFn(c) ? "Select one function on the canvas first" : false),
    run: (c) => openFunctionEditor(c.targets[0]!),
  },
]);

/** The canvas function menu's entry; empty for anything else. */
export function functionEditorMenu(envId: string, id: string): MenuEntry[] {
  return resourceOf(envId, id)?.kind === "function" ? [actionItem("function.openEditor", { envId, targets: [id] }, "Open in VS Code")] : [];
}
