// Settings, Nodes (D350): the machines of this Kild, for instance admins. One
// card per machine with its state as a dot and a word, its load on the
// capacity planner's bars and what runs there; the server's own first. With two
// or more, how they talk to each other stands above the cards (./Mesh). Add a
// node opens the join sheet; a card opens the node's details. The card's
// context menu, its "more" button and the sheet have the same actions.
//
// Research: Coolify's servers (validate again in place, install what is
// missing), Tailscale's machines (state, address and last seen per row, a "..."
// menu per machine), Portainer's Edge agent and Rancher's cluster import (copy
// one command, the machine dials out and shows up by itself), Nomad (closing a
// node for new work and draining it are two switches).
import { Link } from "@tanstack/react-router";
import { ArrowLeft, Box, Boxes, Camera, Globe, Hammer, HardDrive, Laptop, ListFilter, Plus, Server, ShieldAlert, TerminalSquare, TriangleAlert, type LucideIcon } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useState, type MouseEvent } from "react";
import { setAppContext } from "@/app/context";
import { nodesRoute } from "@/app/router";
import { useNow } from "@/backups/parts";
import { Problem } from "@/data/parts";
import { useKeepFocus } from "@/fixes/keep-focus";
import { GpuChip } from "@/gpu/NodeGpus";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { SettingLink } from "@/settings/SettingLink";
import { Button, IconButton } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { DropdownMenu } from "@/ui/dropdown";
import { EmptyState } from "@/ui/empty-state";
import { inOrder } from "@/ui/in-order";
import type { MenuEntry } from "@/ui/menu-types";
import { Skeleton } from "@/ui/skeleton";
import { Truncated } from "@/ui/tooltip";
import { AddNodeSheet } from "./AddNodeSheet";
import type { JoinToken, Node, NodeList, Work } from "./api";
import { BuildOffer } from "./BuildOffer";
import { asksAddress, builds, byKind, cannotUpdate, clock, countOf, describe, facts, failedChecks, inNetwork, onlyBuilds, rest, ROLES, viasOf, WAYS } from "./logic";
import { nodeMenu, type PageActions } from "./menus";
import { NodeSheet } from "./NodeSheet";
import { Mesh, MeshPlaceholder, useMachineCount } from "./Mesh";
import * as ops from "./ops";
import { asOf, ListenerNotice, MoreButton, StateWord, UsageBars } from "./parts";
import { useIsAdmin, useEmulation, useNodeList, useNodesLive } from "./queries";
import { FitDialog } from "@/needs/FitDialog";
import { RenameDialog } from "./RenameDialog";
import { SwapDialog } from "./SwapDialog";

export function NodesPage() {
  const search = nodesRoute.useSearch();
  const navigate = nodesRoute.useNavigate();
  useEffect(() => setAppContext({ view: "settings", selection: [] }), []);
  const admin = useIsAdmin();
  useNodesLive(admin === true);
  const q = useNodeList(admin === true);
  const list = q.data;
  const emulation = useEmulation(admin === true);
  const now = useNow();
  const connected = list?.nodes.filter(inNetwork).length;
  useMachineCount(connected);
  const [renaming, setRenaming] = useState<Node>();
  /** Opening is a step back can undo; closing is not one of its own. */
  const set = (s: typeof search) => void navigate({ search: s, replace: Object.keys(s).length === 0 });
  const page: PageActions = {
    open: (n) => set({ node: n.id }),
    rename: setRenaming,
    replace: (n) => set({ add: true, replace: n.id }),
    swap: (n) => set({ ...search, swap: n.id }),
    asksAddress: (n) => !!list && asksAddress(list.listener, n),
    vias: viasOf(list?.listener.ways),
    emulation: emulation.data,
    emulationError: emulation.data ? undefined : emulation.error,
  };
  const only = list?.nodes.length === 1;
  const off = list && !list.adding;

  return (
    <div ref={inOrder} className="mx-auto h-full max-w-4xl overflow-y-auto px-2 pt-4 pb-24" style={{ scrollbarGutter: "stable" }}>
      <div className="mb-3 flex items-center gap-3">
        <IconButton label="Back to settings" icon={ArrowLeft} onClick={() => navigate({ to: "/settings" })} />
        <h1 className="font-display text-2xl font-semibold">Nodes</h1>
        <span className="flex-1" />
        {list && !only && (
          <Button size="sm" variant="ghost" icon={ListFilter} onClick={() => set({ fit: true })}>
            Which fit?
          </Button>
        )}
        {admin !== false && (
          <Button size="sm" variant="primary" icon={Plus} disabled={!list || off} onClick={() => set({ add: true })}>
            Add a node
          </Button>
        )}
      </div>
      <p className="mb-4 max-w-2xl text-xs text-pretty text-fg-subtle">
        A node is another machine that runs work for this Kild: services, databases, crons, sandboxes, coding tasks, dev boxes and builds.
        {off && (
          <>
            {" "}
            Adding nodes is switched off: turn on Nodes on the{" "}
            <Link to="/flags" className="text-accent underline-offset-2 outline-none hover:underline k-ring">
              Flags page
            </Link>
            .
          </>
        )}
      </p>

      {admin === false ? (
        <EmptyState icon={ShieldAlert} title="Only instance admins see nodes" body="Nodes are the machines this Kild runs on. Ask an owner or admin of this instance, or to be made an admin on the Team page." />
      ) : q.isError && !list ? (
        <Problem error={q.error} onRetry={() => q.refetch()} />
      ) : (
        <>
          {list && (!only || list.joining.length > 0) && (
            <div className="mb-3 flex flex-col gap-2 empty:hidden">
              <ListenerNotice l={list.listener} />
            </div>
          )}
          <BuildOffer nodes={list?.nodes} />
          {!list && <MeshPlaceholder />}
          {list && connected! > 1 && <Mesh list={list} now={now} page={page} path={search.path} onClosePath={() => set({})} />}
          <ul key={list ? "nodes" : "wait"} className="grid gap-3 md:grid-cols-2" aria-label="Nodes" aria-busy={!list}>
            {list ? (
              <AnimatePresence initial={false} mode="popLayout">
                {list.nodes.map((n) => (
                  <Card key={n.id} n={n} list={list} now={now} page={page} />
                ))}
              </AnimatePresence>
            ) : (
              [0, 1].map((i) => (
                <li key={i}>
                  <Skeleton className={cn("rounded-lg", CARD)} />
                </li>
              ))
            )}
          </ul>
          <Commands joining={list?.joining ?? []} nodes={list?.nodes ?? []} now={now} />
        </>
      )}

      {list && (
        <>
          <AddNodeSheet
            open={!!search.add}
            onClose={() => set({})}
            list={list}
            at={q.dataUpdatedAt}
            fetching={q.isFetching}
            replace={search.replace ? list.nodes.find((n) => !n.server && (n.id === search.replace || n.name === search.replace)) : undefined}
          />
          <NodeSheet id={search.add ? undefined : search.node} list={list} now={now} page={page} onClose={() => set({})} />
        </>
      )}
      <FitDialog open={!!search.fit} onClose={() => set({})} />
      <RenameDialog node={renaming} onClose={() => setRenaming(undefined)} />
      <SwapDialog node={search.swap ? list?.nodes.find((n) => n.id === search.swap || n.name === search.swap) : undefined} onClose={() => set(search.node ? { node: search.node } : {})} />
    </div>
  );
}

/** Every card is this high, the loading ones too: a longer line is cut, never wrapped into the next row. */
const CARD = "h-[18.5rem]";

function Card({ n, list, now, page, ref }: { n: Node; list: NodeList; now: number; page: PageActions; ref?: React.Ref<HTMLLIElement> }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const entries = nodeMenu(n, list.nodes, list.version, page);
  const menu = useContextMenu(() => entries);
  const s = describe(n, now);
  const keep = useKeepFocus(`${n.state} ${!!n.blocked && !n.blocked.switches}`, true); // the button of a state goes with it
  const old = asOf(n, now);
  const kinds = byKind(n.work);
  // What is next to the date on the narrowest page: longer than this, the chips say only their number.
  const tight = kinds.reduce((sum, g) => sum + countOf(g.kind, g.items.length).length, 0) > 24;
  // The whole card opens the node; its own buttons and the menus they open do not.
  const open = (e: MouseEvent<HTMLLIElement>) => {
    const t = e.target as Element;
    if (e.currentTarget.contains(t) && !t.closest("button, a")) page.open(n);
  };
  return (
    // oxlint-disable-next-line jsx-a11y/click-events-have-key-events, jsx-a11y/no-noninteractive-element-interactions -- shortcuts: the name is the button, and every menu entry is also in "more"
    <motion.li
      ref={ref}
      layout={reduce ? false : "position"}
      initial={{ opacity: 0, scale: reduce ? 1 : 0.92 }}
      animate={{ opacity: 1, scale: 1 }}
      exit={{ opacity: 0, scale: reduce ? 1 : 0.94 }}
      transition={spring}
      onClick={open}
      onContextMenu={menu}
      className={cn("flex flex-col gap-3 rounded-lg bg-surface p-4 shadow-[0_0_0_1px_var(--color-line)] transition-shadow duration-[calc(160ms*var(--k-dur,1))] hover:shadow-[0_0_0_1px_var(--color-line-strong)]", CARD)}
    >
      <div className="flex items-start gap-2.5">
        <Server size={16} aria-hidden className="mt-0.5 shrink-0 text-fg-muted" />
        <div className="min-w-0 flex-1">
          <div className="flex h-5 items-center gap-2">
            <button type="button" onClick={() => page.open(n)} className="flex min-w-0 rounded-xs text-[13px] font-medium text-fg outline-none k-ring">
              <Truncated>{n.server ? "Server" : n.name}</Truncated>
            </button>
            {n.server && <span className="shrink-0 rounded-full bg-tint/[0.07] px-1.5 text-[10px] leading-4 font-medium text-fg-muted">This Kild</span>}
            {!n.server && n.public && <span title="Visitors reach your services here too" className="shrink-0 rounded-full bg-tint/[0.07] px-1.5 text-[10px] leading-4 font-medium text-fg-muted">Public</span>}
            {n.via && n.via !== "tcp" && <span title={`How it connects. ${WAYS[n.via].text}`} className="shrink-0 rounded-full bg-tint/[0.07] px-1.5 text-[10px] leading-4 font-medium text-fg-muted">{WAYS[n.via].title}</span>}
            {list.nodes.length > 1 && builds(n) && <span title={ROLES.find((r) => r.role === n.role)![n.server ? "server" : "text"]} className="shrink-0 rounded-full bg-tint/[0.07] px-1.5 text-[10px] leading-4 font-medium text-fg-muted">{onlyBuilds(n) ? "Builds only" : "Builds"}</span>}
            {n.warnings.length > 0 && <TriangleAlert size={12} aria-label="It has a warning" className="shrink-0 text-warning" />}
          </div>
          <Truncated as="p" className="h-4 text-2xs leading-4 text-fg-subtle">
            {facts(n) || "It has not said what it is yet"}
          </Truncated>
        </div>
        <span className="-mt-1 -mr-1.5">
          <MoreButton n={n} entries={entries} />
        </span>
      </div>
      <div className="flex flex-col gap-0.5">
        <div {...keep} tabIndex={-1} className="flex h-6 items-center justify-between gap-2 outline-none">
          <StateWord n={n} now={now} />
          <Quick n={n} list={list} page={page} />
        </div>
        <Truncated as="p" className="line-clamp-2 h-8 text-2xs leading-4 text-pretty whitespace-normal text-fg-subtle">
          {n.state === "ready" && n.warnings[0] ? n.warnings[0] : s.detail}
        </Truncated>
      </div>
      <UsageBars n={n} />
      <div className="mt-auto flex h-6 items-center justify-between gap-2">
        <div className="flex min-w-0 items-center gap-1 overflow-hidden">
          {n.server ? (
            <span className="truncate text-2xs text-fg-subtle">Everything that is not on a node</span>
          ) : n.work.length ? (
            kinds.map((g) => <WorkChip key={g.kind} kind={g.kind} items={g.items} tight={tight} onAll={() => page.open(n)} />)
          ) : (
            <span className="truncate text-2xs text-fg-subtle">Nothing runs here</span>
          )}
        </div>
        <span className="flex shrink-0 items-center gap-2">
          <GpuChip node={n.id} tight={tight} />
          <span className="tabular text-2xs text-fg-subtle">{old || (n.joinedAt ? `Joined ${clock(n.joinedAt, now)}` : "")}</span>
        </span>
      </div>
    </motion.li>
  );
}

/** The one thing a state asks for, without opening the menu. */
function Quick({ n, list, page }: { n: Node; list: NodeList; page: PageActions }) {
  const of = (label: string, onClick: () => unknown) => (
    <Button size="xs" onClick={() => onClick() as Promise<unknown>}>
      {label}
    </Button>
  );
  // store-read-ok: drainNode runs on the click
  if (n.state === "draining") return n.drain?.asks ? of(`${rest(n)} the rest…`, () => ops.drainNode(n, true)) : of("Cancel drain", () => ops.cancelDrain(n));
  if (n.state === "drained" || n.state === "cordoned") return of("Allow new work", () => ops.setCordon(n, false));
  if (n.state === "needs_update" && !cannotUpdate(n, list.nodes, list.version)) return of("Update", () => ops.updateNode(n, list.version));
  if ((n.state === "not_ready" || n.state === "ready") && !n.stale && failedChecks(n).length) return of("Show the fix", () => page.open(n));
  if (n.blocked && !n.blocked.switches) return of("Use HTTP instead", () => ops.overHttp(n));
  if (n.state === "unreachable") return of("What to do", () => page.open(n));
  return null;
}

const KIND_ICON: Record<string, LucideIcon> = { sandbox: Boxes, "dev box": Laptop, service: Box, volume: HardDrive, snapshot: Camera, build: Hammer };
/** Names a chip's menu lists before it sends you to the whole list. */
const CHIP_NAMES = 12;

/** "3 sandboxes": one click lists them by name, the next opens one. */
function WorkChip({ kind, items, tight, onAll }: { kind: string; items: Work[]; tight: boolean; onAll(): void }) {
  const Icon = KIND_ICON[kind];
  const entries: MenuEntry[] = items.slice(0, CHIP_NAMES).map((w) => ({
    kind: "item",
    label: w.name,
    disabled: ops.cannotOpen(w),
    onSelect: () => void ops.openWork(w),
  }));
  if (items.length > CHIP_NAMES) entries.push({ kind: "separator" }, { kind: "item", label: `Show all ${items.length}`, onSelect: onAll });
  return (
    <DropdownMenu
      entries={entries}
      trigger={
        <button type="button" aria-label={countOf(kind, items.length)} title={tight ? countOf(kind, items.length) : undefined} className="tabular flex h-6 shrink-0 items-center gap-1 rounded-full bg-tint/[0.05] px-2 text-2xs text-fg-muted outline-none transition-[background-color,color,scale] duration-150 ease-out hover:bg-tint/[0.09] hover:text-fg active:scale-[0.96] k-ring">
          {Icon && <Icon size={11} aria-hidden />}
          {tight && Icon ? items.length : countOf(kind, items.length)}
        </button>
      }
    />
  );
}

/** Commands nobody used yet. Below the cards, so making or revoking one moves no card. */
function Commands({ joining, nodes, now }: { joining: JoinToken[]; nodes: Node[]; now: number }) {
  const spring = useSpring("snappy");
  return (
    <AnimatePresence initial={false}>
      {joining.length > 0 && (
        <motion.section key="commands" initial={{ opacity: 0 }} animate={{ opacity: 1 }} exit={{ opacity: 0 }} transition={spring} className="mt-6" aria-label="Open commands">
          <h2 className="text-[13px] font-medium text-fg">Open commands</h2>
          <p className="mt-0.5 mb-2 text-2xs text-pretty text-fg-subtle">
            Each lets one machine join and is shown only when it is made. How long they last: <SettingLink k="cluster.join.ttl" />.
          </p>
          <ul className="overflow-hidden rounded-lg bg-surface shadow-[0_0_0_1px_var(--color-line)]">
            <AnimatePresence initial={false}>
              {joining.map((t) => (
                <Command key={t.id} t={t} now={now} takes={t.replace && (nodes.find((n) => n.id === t.replace)?.name ?? t.replace)} />
              ))}
            </AnimatePresence>
          </ul>
        </motion.section>
      )}
    </AnimatePresence>
  );
}

function Command({ t, now, takes }: { t: JoinToken; now: number; takes?: string }) {
  const spring = useSpring("snappy");
  const b = t.blocked;
  const keep = useKeepFocus(String(!!b && !b.switches), true);
  const http = () => ops.commandVia(t.id, "http");
  const menu = useContextMenu(() => [
    { kind: "item", label: "Use HTTP instead", icon: Globe, disabled: b ? b.switches && "It does already" : "No machine waits with it", onSelect: () => void http() },
    { kind: "separator" },
    { kind: "item", label: "Revoke…", danger: true, onSelect: () => void ops.revokeCommand(t) },
  ]);
  const goesOver = b?.waits ? `${b.hostname || "The machine"} goes over to HTTP` : `Run it on ${b?.hostname || "that machine"} again: it uses HTTP then`;
  const what = b ? (b.switches ? goesOver : `${WAYS[b.via].title} does not get through to ${b.hostname || "a machine"}: ${b.reason}`) : takes ? `Takes the place of ${takes}` : t.name ? `Adds ${t.name}` : "Adds a machine";
  return (
    <motion.li initial={{ height: 0, opacity: 0 }} animate={{ height: 40, opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} onContextMenu={menu} className="overflow-hidden not-first:border-t not-first:border-line">
      <div {...keep} tabIndex={-1} className="flex h-10 items-center gap-2.5 px-4 text-xs outline-none">
        {b && !b.switches ? <TriangleAlert size={13} aria-label="Needs you" className="shrink-0 text-warning" /> : <TerminalSquare size={13} aria-hidden className="shrink-0 text-fg-subtle" />}
        <Truncated className="min-w-0 text-fg">{what}</Truncated>
        <span className="tabular shrink-0 text-fg-subtle">until {clock(t.expiresAt, now)}</span>
        <span className="flex-1" />
        {b && !b.switches && (
          <Button size="xs" onClick={http}>
            Use HTTP instead
          </Button>
        )}
        <Button size="xs" variant="ghost" onClick={() => ops.revokeCommand(t)}>
          Revoke
        </Button>
      </div>
    </motion.li>
  );
}
