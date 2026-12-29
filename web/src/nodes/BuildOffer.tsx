// "A node can build your images": on the Nodes page while the server builds them all
// and a node could do that (D413). Nothing changes by itself after an update, as a
// machine that builds sees source code and secrets, so this is how people hear of it.
// It goes once a node builds, and when somebody hides it.
//
// Research: Apple's HIG on offering a feature where it helps, once and with a way to
// dismiss it that stays; the same as src/sources/AccessPrompt.tsx. Web Vitals on layout
// shift: what is there after loading keeps its place while the page loads.
import { Hammer, SlidersHorizontal, X } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useRef, useState } from "react";
import { router } from "@/app/router";
import { useSpring } from "@/lib/motion";
import { writeSetting } from "@/settings/screen-write";
import { useSetting } from "@/settings/store";
import { Button, IconButton } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { DropdownMenu } from "@/ui/dropdown";
import type { MenuEntry } from "@/ui/menu-types";
import { Skeleton } from "@/ui/skeleton";
import { toast } from "@/ui/toast";
import type { Node } from "./api";
import { archTitle, couldBuild } from "./logic";
import * as ops from "./ops";

const OFFER = "ui.nodes.offer_builds";
const HEIGHT = "kild.nodes.offer";
/** How high it was last time, 0 when it was not there. */
function before(): number {
  try {
    return Number(localStorage.getItem(HEIGHT)) || 0;
  } catch {
    return 0;
  }
}

async function hide() {
  if (await writeSetting(OFFER, false)) toast({ title: "The offer is hidden", description: "What a machine is for is on its page and in its menu.", undo: () => writeSetting(OFFER, true) });
}

/** nodes: undefined while they load. */
export function BuildOffer({ nodes }: { nodes: readonly Node[] | undefined }) {
  const on = useSetting(OFFER);
  const spring = useSpring("snappy");
  const box = useRef<HTMLDivElement>(null);
  const [height] = useState(before);
  const could = nodes && on ? couldBuild(nodes) : [];
  const shown = could.length > 0;
  useEffect(() => {
    if (!nodes) return;
    try {
      localStorage.setItem(HEIGHT, String((shown && box.current?.offsetHeight) || 0));
    } catch {
      // private mode: the next visit starts without it
    }
  }, [nodes, shown]);
  if (!nodes) return height > 0 ? <Skeleton className="mb-3 rounded-lg" style={{ height }} /> : null;
  return (
    <AnimatePresence initial={false}>
      {shown && (
        <motion.div key="offer" initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="-m-px overflow-hidden p-px">
          <div ref={box}>
            <Offer could={could} />
          </div>
          <div className="h-3" />
        </motion.div>
      )}
    </AnimatePresence>
  );
}

function Offer({ could }: { could: readonly Node[] }) {
  const entry = (n: Node, label: string): MenuEntry => ({ kind: "item", label, icon: Hammer, onSelect: () => void ops.setRole(n, "services_and_builds") });
  const each = could.map((n) => entry(n, `${n.name} (${archTitle(n.arch ?? "")})`));
  const [one] = could;
  const menu = useContextMenu(() => [
    ...(could.length === 1 ? [entry(one!, `Let ${one!.name} build…`)] : ([{ kind: "submenu", label: "Let a node build", icon: Hammer, items: each }] satisfies MenuEntry[])),
    { kind: "item", label: "Settings of builds on nodes…", icon: SlidersHorizontal, onSelect: () => void router.navigate({ to: "/settings", hash: "build.nodes.use_server" }) },
    { kind: "separator" },
    { kind: "item", label: "Hide", icon: X, onSelect: () => void hide() },
  ]);
  return (
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- the menu is a shortcut: its actions are the buttons
    <section aria-label="Builds on nodes" onContextMenu={menu} className="flex items-start gap-3 rounded-lg bg-surface p-4 shadow-[0_0_0_1px_var(--color-line)]">
      <span className="grid size-7 shrink-0 place-items-center rounded-md bg-accent/12 text-accent">
        <Hammer size={14} aria-hidden />
      </span>
      <div className="flex min-w-0 flex-1 flex-wrap items-center gap-x-4 gap-y-2.5">
        <div className="min-w-56 flex-1">
          <h2 className="text-[13px] leading-5 font-medium text-fg">{could.length === 1 ? `${one!.name} can build your images` : "A node can build your images"}</h2>
          <p className="text-xs text-pretty text-fg-muted">The server builds them all now, beside everything it runs. A node builds with what its services leave free, and the image gets to where it runs by itself.</p>
        </div>
        {could.length === 1 ? (
          <Button size="sm" onClick={() => ops.setRole(one!, "services_and_builds")}>
            Let it build…
          </Button>
        ) : (
          <DropdownMenu align="end" entries={each} trigger={<Button size="sm">Let a node build…</Button>} />
        )}
      </div>
      <IconButton label="Hide" icon={X} size="icon-sm" className="-mt-1 -mr-1.5" onClick={hide} />
    </section>
  );
}
