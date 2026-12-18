// "?" cheat sheet: every action that has a shortcut, grouped, searchable.
import { useState } from "react";
import { actionCtx, actionTitle, allActions } from "@/actions/registry";
import { useSetting } from "@/settings/store";
import { Dialog } from "@/ui/dialog";
import { SearchInput } from "@/ui/input";
import { Kbd } from "@/ui/kbd";
import { isSequence } from "./hotkeys";
import { setOverlay, useOverlay } from "./overlays";

export function ShortcutSheet() {
  const open = useOverlay() === "shortcuts";
  const [q, setQ] = useState("");
  const singles = useSetting("ui.shortcuts.enabled");
  const nativeEscape = useSetting("ui.menu.native_escape");
  return (
    <Dialog
      open={open}
      onOpenChange={(o) => setOverlay(o ? "shortcuts" : null)}
      title="Keyboard shortcuts"
      description={singles ? "Single-key shortcuts work anywhere outside a text field." : "Single-key shortcuts are off (Settings › Shortcuts)."}
      size="lg"
    >
      <SearchInput value={q} onChange={setQ} placeholder="Filter shortcuts" autoFocus />
      <ShortcutGroups q={q} />
      {nativeEscape && (
        <p className="mt-3 text-2xs text-fg-subtle">Shift + right-click opens the browser's own menu.</p>
      )}
    </Dialog>
  );
}

/** Mounts with the open dialog, so the context and every binding (ui.shortcuts.*) are read fresh on each opening. */
function ShortcutGroups({ q }: { q: string }) {
  const c = actionCtx(); // store-read-ok: read on each opening (see above); nothing can rebind while the sheet is open
  const list = allActions()
    .filter((a) => a.shortcut)
    .filter((a) => actionTitle(a, c).toLowerCase().includes(q.toLowerCase()));
  const groups = new Map<string, typeof list>();
  for (const a of list) groups.set(a.group, [...(groups.get(a.group) ?? []), a]);
  return (
    <div className="mt-3 grid max-h-[60vh] grid-cols-2 gap-x-8 gap-y-4 overflow-y-auto pr-1">
      {[...groups].map(([g, items]) => (
        <section key={g}>
          <h3 className="mb-1 text-2xs font-medium text-fg-subtle">{g}</h3>
          <ul>
            {items.map((a) => (
              <li key={a.id} className="flex h-8 items-center justify-between gap-3 border-b border-line text-[13px] last:border-0">
                <span className="truncate text-fg-muted">{actionTitle(a, c)}</span>
                <span className="flex items-center gap-1 text-2xs text-fg-subtle">
                  {isSequence(a.shortcut!) ? (
                    <>
                      <Kbd keys={[a.shortcut![0]!]} /> then <Kbd keys={[a.shortcut![1]!]} />
                    </>
                  ) : (
                    <Kbd keys={a.shortcut!} />
                  )}
                </span>
              </li>
            ))}
          </ul>
        </section>
      ))}
    </div>
  );
}
