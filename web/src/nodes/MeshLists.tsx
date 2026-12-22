// The network when it has too many machines to draw: on the left what is not
// direct, one line for each machine that has the trouble, and on the right the
// paths of one machine. Both have a fixed height and scroll.
import { ChevronRight } from "lucide-react";
import { useState, type ReactNode } from "react";
import { Problem } from "@/data/parts";
import { cn } from "@/lib/cn";
import { useContextMenu } from "@/ui/context-menu";
import type { MenuEntry } from "@/ui/menu-types";
import { Select } from "@/ui/select";
import { Skeleton } from "@/ui/skeleton";
import { Truncated } from "@/ui/tooltip";
import { SERVER, type MeshOverview, type MeshPath, type Node } from "./api";
import { pathMenu } from "./menus";
import { exceptions, exceptionText, latencyText, PATH_WORD, pairTitle, pathLabel, titleOf, type Exception } from "./mesh-logic";
import { LineMark } from "./MeshPicture";
import * as ops from "./ops";
import { useMesh } from "./queries";

export function MeshLists({ nodes, o, entriesOf }: { nodes: Node[]; o?: MeshOverview; entriesOf(n: Node): MenuEntry[] }) {
  const [picked, setPicked] = useState(SERVER);
  const of = nodes.some((n) => n.id === picked) ? picked : SERVER;
  const own = useMesh(!!o?.on && !o.listed, of);
  const paths = (o?.listed ? o : own.data)?.paths.filter((p) => p.a === of || p.b === of);
  const apart = o && exceptions(o);
  return (
    <div className="grid h-full grid-cols-2 grid-rows-[minmax(0,1fr)] gap-4">
      <Column title="Not direct" label="Paths that are not direct" busy={!apart}>
        {!apart ? (
          <Waiting />
        ) : apart.length ? (
          apart.map((x) => (x.hub ? <Hub key={x.state + x.hub.id} x={x} id={x.hub.id} name={x.hub.name} on={x.hub.id === of} node={nodes.find((n) => n.id === x.hub!.id)} entriesOf={entriesOf} onPick={setPicked} /> : <PathRow key={x.paths[0]!.id} p={x.paths[0]!} o={o} />))
        ) : (
          <Note>{!o.on ? "There are no paths to show." : o.relay === "always" ? "Every path does what mesh.relay says." : "Every path is direct."}</Note>
        )}
      </Column>
      <Column
        title="Paths of"
        label="Paths"
        busy={!paths}
        action={<Select aria-label="Machine" variant="bare" className="h-7 max-w-48 text-xs" value={of} onChange={setPicked} items={nodes.map((n) => ({ value: n.id, label: titleOf(n.id, n.name) }))} />}
      >
        {paths ? (
          paths.length ? (
            paths.map((p) => <PathRow key={p.id} p={p} o={o!} from={of} />)
          ) : (
            <Note>There are no paths to show.</Note>
          )
        ) : own.isError ? (
          <li>
            <Problem error={own.error} onRetry={() => own.refetch()} />
          </li>
        ) : (
          <Waiting />
        )}
      </Column>
    </div>
  );
}

function Column({ title, label, busy, action, children }: { title: string; label: string; busy: boolean; action?: ReactNode; children: ReactNode }) {
  return (
    <div className="flex min-h-0 min-w-0 flex-col">
      <div className="mb-1 flex h-7 shrink-0 items-center gap-1.5">
        <h3 className="text-xs font-medium text-fg-muted">{title}</h3>
        {action}
      </div>
      <ul aria-label={label} aria-busy={busy} className="min-h-0 flex-1 overflow-y-auto rounded-lg bg-surface-2 p-1">
        {children}
      </ul>
    </div>
  );
}

const Note = ({ children }: { children: ReactNode }) => <li className="px-2.5 py-1.5 text-xs text-fg-subtle">{children}</li>;
const Waiting = () => [0, 1, 2].map((i) => (
  <li key={i} className="flex h-8 items-center px-2.5">
    <Skeleton className="h-3 w-full" />
  </li>
));

const ROW = "flex h-8 w-full items-center gap-2.5 rounded-md px-2.5 text-left text-[13px] text-fg outline-none transition-[background-color,scale] duration-150 ease-out hover:bg-tint/[0.05] active:scale-[0.985] k-ring";

/** One path. from: the machine whose list this is, so only the other one is named. */
function PathRow({ p, o, from }: { p: MeshPath; o: MeshOverview; from?: string }) {
  const menu = useContextMenu(() => pathMenu(p, o));
  return (
    <li>
      <button type="button" aria-label={pathLabel(p)} onClick={() => ops.openPath(p.id)} onContextMenu={menu} className={ROW}>
        <LineMark state={p.state} />
        <Truncated className="min-w-0 flex-1">{!from ? pairTitle(p) : p.a === from ? p.bName : titleOf(p.a, p.aName)}</Truncated>
        <span className={cn("shrink-0 text-2xs", p.state === "down" ? "text-crashed" : "text-fg-subtle")}>{PATH_WORD[p.state]}</span>
        <span className="tabular w-14 shrink-0 text-right text-2xs text-fg-muted">{latencyText(p.latencyMs)}</span>
      </button>
    </li>
  );
}

/** A machine whose paths have the same trouble: a click lists them on the right. */
function Hub({ x, id, name, on, node, entriesOf, onPick }: { x: Exception; id: string; name: string; on: boolean; node?: Node; entriesOf(n: Node): MenuEntry[]; onPick(id: string): void }) {
  const menu = useContextMenu(() => (node ? entriesOf(node) : []));
  return (
    <li>
      <button type="button" aria-pressed={on} onClick={() => onPick(id)} onContextMenu={menu} className={cn(ROW, on && "bg-tint/[0.05]")}>
        <LineMark state={x.state} />
        <Truncated className="min-w-0 flex-1">
          {titleOf(id, name)} <span className={x.state === "down" ? "text-crashed" : "text-fg-subtle"}>{exceptionText(x)}</span>
        </Truncated>
        <ChevronRight size={13} aria-hidden className="shrink-0 text-fg-subtle" />
      </button>
    </li>
  );
}
