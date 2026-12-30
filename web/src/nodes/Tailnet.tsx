// The Linux machines of the tailnet that are no nodes yet, below the card Tailscale
// in Add a node (D463). One click names the command after the machine it is for, a
// second one takes that back. Nothing is shown where there are none.
//
// Research: Tailscale's machine lists (its Machine Explorer for VS Code) show a name
// and a dot for online; a search from more than about six, below which scanning is
// faster (Nielsen Norman Group, dropdowns). The names are somebody else's text, so
// what a node is called comes from the server, which made it valid (machine.node).
// https://tailscale.com/docs/integrations/vscode-extension
// https://nngroup.com/articles/dropdown-list
import { AnimatePresence, motion } from "motion/react";
import { Copy, Tag } from "lucide-react";
import { useState } from "react";
import { Reveal } from "@/forms/widgets/common";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { useSetting } from "@/settings/store";
import { Button } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { SearchInput } from "@/ui/input";
import type { TailnetMachine } from "./api";
import { copy } from "./ops";

/** still: a machine used the command and leaves the list, which keeps its place for what is below. */
export function Tailnet({ machines, name, still, onPick }: { machines: readonly TailnetMachine[]; /** What the node will be called. */ name: string; still: boolean; onPick(name: string): Promise<unknown> }) {
  const [shown, setShown] = useState(machines);
  if (!still && machines !== shown) setShown(machines);
  const [find, setFind] = useState("");
  const many = shown.length > useSetting("ui.nodes.tailnet_search_from");
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const words = many ? find.trim().toLowerCase() : "";
  const found = shown.filter((m) => m.name.toLowerCase().includes(words) || m.address.startsWith(words));
  const none = found.length || !shown.length ? "" : "No machine there is called that.";
  return (
    <Reveal show={shown.length > 0}>
      {/* Room for the rings, which are drawn around what is inside. */}
      <div className="flex flex-col gap-2 px-px pt-2 pb-px">
        {many && <SearchInput aria-label="Search the machines of your tailnet" placeholder={`Search ${shown.length} machines`} value={find} onChange={setFind} />}
        {/* As high while somebody searches as before. Half a row shows that there are more. */}
        <ul aria-label="Name it after a machine of your tailnet" className={cn("flex flex-wrap content-start gap-1.5", many && "-mx-px h-[6.375rem] overflow-y-auto p-px")}>
          <AnimatePresence initial={false} mode="popLayout">
            {found.map((m) => (
              <motion.li key={m.address} layout={reduce ? false : "position"} initial={{ opacity: 0, scale: reduce ? 1 : 0.92 }} animate={{ opacity: 1, scale: 1 }} exit={{ opacity: 0, scale: reduce ? 1 : 0.92 }} transition={spring} className="max-w-full">
                <Machine m={m} on={name === m.node} onPick={onPick} />
              </motion.li>
            ))}
          </AnimatePresence>
          {none && (
            <li aria-hidden className="text-xs text-fg-subtle">
              {none}
            </li>
          )}
        </ul>
        <output className="sr-only">{none}</output>
      </div>
    </Reveal>
  );
}

function Machine({ m, on, onPick }: { m: TailnetMachine; on: boolean; onPick(name: string): Promise<unknown> }) {
  const pick = () => onPick(on ? "" : m.node);
  const menu = useContextMenu(() => [
    { kind: "item", label: "Name it after this machine", icon: Tag, checked: on, onSelect: () => void pick() },
    { kind: "item", label: "Copy its address", icon: Copy, onSelect: () => void copy(m.address, "its address") },
  ]);
  return (
    <Button size="xs" aria-pressed={on} aria-label={m.online ? undefined : `${m.name}, offline`} title={`${m.address}, ${m.online ? "online" : "offline"}`} className="max-w-full aria-pressed:shadow-[0_0_0_1px_var(--color-accent)]" onClick={pick} onContextMenu={menu}>
      {/* A ring, not only another colour. */}
      <span aria-hidden className={cn("size-1.5 shrink-0 rounded-full transition-[background-color,box-shadow] duration-200", m.online ? "bg-live" : "shadow-[inset_0_0_0_1px_var(--color-fg-faint)]")} />
      <span className={cn("max-w-52 truncate font-mono text-[11.5px]", !m.online && "text-fg-muted")}>{m.name}</span>
    </Button>
  );
}
