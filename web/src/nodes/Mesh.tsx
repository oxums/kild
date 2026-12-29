// The Network section of the Nodes page (D353): how every two machines of this
// Kild talk. One sentence for all of it, then a picture (a handful of machines)
// or two lists (more: ui.nodes.mesh.picture_max), and what is in use of the
// address ranges. A line opens the path's sheet; what a machine needs to take
// part is one click away in the section itself. With one machine there is no
// network and nothing of this is on the page, nor asked for.
//
// Research: a line drawing reads well for about 20 machines with few lines, and
// here everyone has a line to everyone, so it stops much earlier (Fekete, GD
// 2014, slides); a machine's own lines stand out under the pointer (Netmaker);
// dashes for the indirect way, red for none (UniFi, Omada), and a gap and a
// word besides, as colour alone is not enough (WCAG 1.4.1); direct or relayed
// with its latency (Tailscale), the reason beside a dead link (Weave Net).
import { useQuery } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { MoreHorizontal } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useState } from "react";
import { projectsQuery } from "@/api/queries";
import { Problem } from "@/data/parts";
import { useSpring } from "@/lib/motion";
import { StatusGlyph } from "@/screens/doctor-parts";
import { SettingLink, SettingText } from "@/settings/SettingLink";
import { useSetting } from "@/settings/store";
import { Button, IconButton } from "@/ui/button";
import { Dialog } from "@/ui/dialog";
import { DropdownMenu } from "@/ui/dropdown";
import { Skeleton } from "@/ui/skeleton";
import { Truncated } from "@/ui/tooltip";
import type { MeshMove, NodeList, NodesCheck } from "./api";
import { inNetwork } from "./logic";
import { meshMenu, nodeMenu, type PageActions } from "./menus";
import { changesText, envCount, headline, movesText, pictureHeight, troubled, who, titleOf } from "./mesh-logic";
import { MeshLists } from "./MeshLists";
import { MeshPicture } from "./MeshPicture";
import * as ops from "./ops";
import { CheckFix, sentence } from "./parts";
import { PathSheet } from "./PathSheet";
import { useMesh } from "./queries";

/** The two lists are this high, whatever is in them. */
const LISTS = 320;
/** What is above and below the picture: the header, the foot and the space around them. */
const REST = 28 + 12 + 12 + 24 + 32;
const bodyHeight = (machines: number, max: number) => (machines > max ? LISTS : pictureHeight(machines));

const COUNT = "kild.nodes";
/** How many machines the page showed last time, so its place is kept until the list is there. */
function machinesBefore(): number {
  try {
    return Number(localStorage.getItem(COUNT)) || 1;
  } catch {
    return 1;
  }
}
/** Stands in for the section while the page does not know yet how many machines there are. */
export function MeshPlaceholder() {
  const max = useSetting("ui.nodes.mesh.picture_max");
  const [n] = useState(machinesBefore);
  if (n < 2) return null;
  return (
    <div className="mb-3" style={{ height: bodyHeight(n, max) + REST }}>
      <Skeleton className="h-full rounded-lg" />
    </div>
  );
}
/** Remembers it for the next visit. */
export function useMachineCount(n: number | undefined) {
  useEffect(() => {
    if (n === undefined) return;
    try {
      localStorage.setItem(COUNT, String(n));
    } catch {
      // private mode: the next visit starts without it
    }
  }, [n]);
}

export function Mesh({ list, now, page, path, onClosePath }: { list: NodeList; now: number; page: PageActions; path: string | undefined; onClosePath(): void }) {
  const q = useMesh(true);
  const o = q.data;
  const max = useSetting("ui.nodes.mesh.picture_max");
  const gentle = useSpring("gentle");
  const spring = useSpring("snappy");
  const [fixes, setFixes] = useState(false);
  const [moves, setMoves] = useState(false);
  // What changed since the last answer, for people who do not see the lines.
  const [seen, setSeen] = useState(o);
  const [said, setSaid] = useState("");
  if (o && o !== seen) {
    setSeen(o);
    const next = seen ? changesText(seen, o) : "";
    if (next) setSaid(next);
  }

  const nodes = list.nodes.filter(inNetwork);
  const entriesOf = (n: NodeList["nodes"][number]) => nodeMenu(n, list.nodes, list.version, page);
  const head = o && headline(o);
  const wrong: (Pick<NodesCheck, "name" | "detail" | "fix" | "command"> & { id: string })[] = o
    ? [
        ...(o.problem ? [{ id: "", name: "Not up to date", detail: sentence(o.problem) }] : []),
        ...troubled(o).map((m) => ({ id: m.id, name: titleOf(m.id, m.name), detail: sentence(m.problem!), fix: m.fix && sentence(m.fix), command: m.command })),
      ]
    : [];
  const open = fixes && wrong.length > 0;
  const failed = q.isError && !o;
  return (
    <motion.section
      aria-label="Network"
      initial={{ opacity: 0 }}
      animate={{ opacity: 1 }}
      transition={gentle}
      className="mb-3 flex flex-col rounded-lg bg-surface p-4 shadow-[0_0_0_1px_var(--color-line)]"
    >
      <div className="flex h-7 items-center gap-2.5">
        <h2 className="text-[13px] font-medium text-fg">Network</h2>
        {head ? (
          <>
            <StatusGlyph status={head.status} />
            <Truncated className="tabular min-w-0 flex-1 text-xs text-fg-muted">
              <SettingText text={head.text} />
            </Truncated>
          </>
        ) : failed ? (
          <span className="flex-1" />
        ) : (
          <span className="flex-1">
            <Skeleton className="h-3 w-48" />
          </span>
        )}
        {wrong.length > 0 ? (
          <Button size="xs" aria-expanded={open} onClick={() => setFixes(!open)}>
            {open ? "Hide" : !wrong.some((w) => w.fix) ? "Show why" : wrong.length === 1 ? "Show the fix" : "Show the fixes"}
          </Button>
        ) : (
          head?.path && (
            <Button size="xs" onClick={() => ops.openPath(head.path!.id)}>
              {head.path.fix ? "Show the fix" : "Show why"}
            </Button>
          )
        )}
        <span className="-mr-1.5">
          <DropdownMenu align="end" entries={meshMenu(o, () => setMoves(true))} trigger={<IconButton label="More for the network" size="icon-sm" icon={MoreHorizontal} />} />
        </span>
      </div>
      <AnimatePresence initial={false}>
        {open && (
          <motion.ul key="fixes" aria-label="What to fix" initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="overflow-hidden">
            {wrong.map((w) => (
              <li key={w.id} className="mt-2 rounded-lg bg-surface-2 px-3.5 py-2.5">
                <CheckFix check={w} />
              </li>
            ))}
          </motion.ul>
        )}
      </AnimatePresence>
      <div className="my-3" style={{ [failed ? "minHeight" : "height"]: bodyHeight(nodes.length, max) }}>
        {failed ? (
          <Problem error={q.error} onRetry={() => q.refetch()} />
        ) : nodes.length > max ? (
          <MeshLists nodes={nodes} o={o} entriesOf={entriesOf} />
        ) : (
          <MeshPicture nodes={nodes} o={o} now={now} entriesOf={entriesOf} onOpen={page.open} />
        )}
      </div>
      <div className="flex h-6 items-center justify-between gap-3 text-2xs text-fg-subtle">
        {o?.on && (
          <span className="tabular truncate">
            {o.pool.used} of {o.pool.total} address ranges in use, from <SettingLink k="network.ipv4_pool" />
          </span>
        )}
        {o && o.moves.length > 0 && (
          <Button size="xs" variant="ghost" className="tabular shrink-0" onClick={() => setMoves(true)}>
            {movesText(o.moves)}
          </Button>
        )}
      </div>
      <p className="sr-only" aria-live="polite">
        {said}
      </p>
      <Moves open={moves} moves={o?.moves ?? []} onClose={() => setMoves(false)} />
      <PathSheet id={path} o={o} now={now} onClose={onClosePath} />
    </motion.section>
  );
}

/** The environments that get another address range, with where each is and what changes. */
function Moves({ open, moves, onClose }: { open: boolean; moves: MeshMove[]; onClose(): void }) {
  const known = useQuery({ ...projectsQuery, enabled: open }).data;
  const n = envCount(moves);
  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && onClose()}
      title="Environments that move"
      description={n ? "Each gets another address range with its next deployment. Until then it keeps the one it has, and both work until its last old container is gone." : "None has to move any more."}
      footer={
        <Button size="sm" variant="ghost" onClick={onClose}>
          Close
        </Button>
      }
    >
      <ul aria-label="Environments that move" className="flex max-h-80 flex-col overflow-y-auto rounded-lg bg-surface-2 p-1 empty:hidden">
        {moves.map((m) => {
          const env = known?.environments.find((e) => e.id === m.environmentId);
          const project = known?.projects.find((p) => p.id === (env?.projectId ?? m.projectId));
          const name = env ? `${project?.name ?? "Project"} / ${env.name}` : m.environmentId;
          return (
            <li key={m.node + m.environmentId} className="flex h-9 items-center gap-3 px-2.5 text-[13px]">
              {env ? (
                <Link to="/p/$projectId/e/$envId" params={{ projectId: env.projectId, envId: env.id }} className="min-w-0 flex-1 truncate rounded-xs text-fg underline-offset-2 outline-none hover:underline k-ring">
                  {name}
                </Link>
              ) : (
                <span className="min-w-0 flex-1 truncate text-fg-muted">{name}</span>
              )}
              <span className="shrink-0 text-2xs text-fg-subtle">on {who(m.node, m.nodeName)}</span>
              <span className="tabular shrink-0 font-mono text-2xs text-fg-muted">
                {m.from || "none"} → {m.to || "picked then"}
              </span>
            </li>
          );
        })}
      </ul>
    </Dialog>
  );
}
