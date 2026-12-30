// /templates/<id>: the sheet over the hub. A template's icon, title, what it
// does, tags and docs, a small diagram of the services it creates (arrows from
// dependsOn, a globe on public ones), what its form asks, and Deploy to… (a
// project and environment, then the usual Add form there). Private ones also
// View source and Delete; broken ones say what, why and the fix instead of
// Deploy. An id that matches nothing gets the not-found view with close matches.
import { ArrowUpRight, Bug, ChevronDown, CopyPlus, FileCode2, Globe, HardDrive, Link2, Lock, Package, Rocket, SearchX, Trash2, Wrench } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState } from "react";
import { useProjects } from "@/api/queries";
import { useAppContext } from "@/app/context";
import { NodeIcon } from "@/canvas/NodeIcon";
import { PlatformWarning } from "@/images/PlatformNote";
import { useReduce, useSpring } from "@/lib/motion";
import { copy } from "@/panel/ops";
import { useSetting } from "@/settings/store";
import { Button } from "@/ui/button";
import { Sheet } from "@/ui/dialog";
import { DropdownMenu } from "@/ui/dropdown";
import { Skeleton } from "@/ui/skeleton";
import { templateIcon } from "../logic";
import { asksText, categoryLabel, closeMatches, diagramLayout, findEntry, hubSummary } from "./logic";
import { deployEntries, duplicate, linkOf, noDelete, removePrivate, report, reportDisabled, useTemplateWorkspaces } from "./ops";
import type { HubEntry } from "./types";

/** The latest non-null value: a closing sheet keeps its content while it slides out. */
function useLast<T>(v: T | undefined): T | undefined {
  const [last, setLast] = useState(v);
  if (v !== undefined && v !== last) setLast(v);
  return v ?? last;
}

export function HubSheet({
  id,
  list,
  loading,
  workspace,
  linked,
  onClose,
  onPick,
  onSource,
}: {
  id?: string;
  list?: HubEntry[];
  loading: boolean;
  workspace?: string;
  /** The link's own workspace (?ws=). */
  linked?: string;
  onClose(): void;
  onPick(e: HubEntry): void;
  onSource(e: HubEntry): void;
}) {
  const shownId = useLast(id);
  const shownWs = useLast(id && (linked ?? ""));
  const entry = shownId && list ? findEntry(list, shownId, workspace, shownWs) : undefined;
  const missing = !!shownId && !!list && !entry;
  const footer = entry ? <Footer e={entry} onDeleted={onClose} /> : undefined;
  return (
    <Sheet
      open={!!id}
      onOpenChange={(o) => !o && onClose()}
      title={entry ? entry.title : missing ? "Template not found" : "Template"}
      description={entry ? hubSummary(entry) : undefined}
      footer={footer}
    >
      {entry ? <Details key={`${entry.workspaceId ?? ""}/${entry.id}`} e={entry} onSource={() => onSource(entry)} /> : missing ? <NotFound id={shownId!} list={list!} onPick={onPick} onBrowse={onClose} /> : loading ? <DetailsSkeleton /> : null}
    </Sheet>
  );
}

function DetailsSkeleton() {
  return (
    <div className="flex flex-col gap-3">
      <Skeleton className="h-10 rounded-md" />
      <Skeleton className="h-28 rounded-md" />
      <Skeleton className="h-6 w-1/2 rounded-sm" />
    </div>
  );
}

function Footer({ e, onDeleted }: { e: HubEntry; onDeleted(): void }) {
  const projects = useProjects().data; // the Deploy to… list follows the projects as they load
  const ctx = useAppContext();
  const locked = noDelete(e, useTemplateWorkspaces().data);
  const noReport = reportDisabled(useSetting("ui.templates.report_url"));
  return (
    <>
      {e.private && (
        <Button size="sm" variant="ghost" icon={Trash2} className="mr-auto text-danger hover:not-disabled:text-danger" disabled={!!locked} title={locked || undefined} onClick={async () => (await removePrivate(e)) && onDeleted()}>
          Delete…
        </Button>
      )}
      {e.broken ? (
        <Button size="sm" icon={Bug} disabled={!!noReport} title={noReport || undefined} onClick={() => report(e)}>
          Report broken…
        </Button>
      ) : (
        <DropdownMenu
          align="end"
          side="top"
          entries={deployEntries(e, projects, ctx)}
          trigger={
            <Button size="sm" variant="primary" icon={Rocket} iconRight={ChevronDown}>
              Deploy to…
            </Button>
          }
        />
      )}
    </>
  );
}

function Details({ e, onSource }: { e: HubEntry; onSource(): void }) {
  const noReport = reportDisabled(useSetting("ui.templates.report_url"));
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const item = (k: number) => ({ initial: { opacity: 0, y: reduce ? 0 : 6 }, animate: { opacity: 1, y: 0 }, transition: { ...spring, delay: reduce ? 0 : k * 0.04 } });
  return (
    <div className="flex flex-col gap-4">
      <motion.div {...item(0)} className="flex items-start gap-3">
        <NodeIcon icon={templateIcon(e)} name={e.title} size={40} />
        <div className="min-w-0 flex-1">
          <p className="text-[13px] text-pretty text-fg-muted">{e.description || "No description."}</p>
          <div className="mt-2 flex flex-wrap items-center gap-1.5 text-2xs">
            <span className="rounded-full bg-tint/[0.07] px-2 leading-5 text-fg-muted">{categoryLabel(e.category)}</span>
            {(e.tags ?? []).map((t) => (
              <span key={t} className="rounded-full bg-tint/[0.04] px-2 leading-5 text-fg-subtle">
                {t}
              </span>
            ))}
            {e.private && (
              <span className="flex items-center gap-1 rounded-full bg-accent/10 px-2 leading-5 text-accent">
                <Lock aria-hidden size={10} /> Private · {e.workspaceName ?? "workspace"}
              </span>
            )}
          </div>
          {e.private && (e.createdByName || e.updatedAt) && (
            <p className="mt-1.5 text-2xs text-fg-subtle">
              Saved{e.createdByName ? ` by ${e.createdByName}` : ""}
              {e.updatedAt ? `, ${new Date(e.updatedAt).toLocaleString(undefined, { dateStyle: "medium", timeStyle: "short" })}` : ""}
              {e.size ? ` · ${(e.size / 1024).toFixed(1)} KiB` : ""}
            </p>
          )}
        </div>
      </motion.div>

      {e.broken && (
        <motion.div {...item(1)} role="alert" className="flex flex-col gap-1 rounded-md bg-warning/[0.08] p-3 text-[13px] shadow-[inset_0_0_0_1px_color-mix(in_oklab,var(--color-warning)_30%,transparent)]">
          <span className="font-medium text-fg">{e.broken.what}</span>
          <span className="text-xs text-pretty text-fg-muted">Why: {e.broken.why}</span>
          <span className="flex items-start gap-1.5 text-xs text-pretty text-fg">
            <Wrench aria-hidden size={12} className="mt-0.5 shrink-0 text-warning" />
            {e.broken.fix}
          </span>
        </motion.div>
      )}

      {e.unavailable && (
        <motion.div {...item(1)}>
          <PlatformWarning message={e.unavailable} />
        </motion.div>
      )}

      <motion.section {...item(2)} aria-label="What it creates" className="flex flex-col gap-2">
        <h3 className="text-2xs font-medium text-fg-subtle">What it creates</h3>
        <Diagram e={e} />
      </motion.section>

      <motion.p {...item(3)} className="text-xs text-fg-muted">
        {asksText(e)}
      </motion.p>

      <motion.div {...item(4)} className="flex flex-wrap gap-1.5">
        {e.docs && (
          <Button size="xs" variant="ghost" icon={ArrowUpRight} onClick={() => void window.open(e.docs, "_blank", "noopener")}>
            Docs
          </Button>
        )}
        <Button size="xs" variant="ghost" icon={FileCode2} onClick={onSource}>
          View source
        </Button>
        <Button size="xs" variant="ghost" icon={Link2} onClick={() => copy(linkOf(e), "the link")}>
          Copy link
        </Button>
        <Button size="xs" variant="ghost" icon={CopyPlus} disabled={!!e.broken && !e.private} onClick={() => duplicate(e)}>
          Duplicate as my template
        </Button>
        {!e.broken && (
          <Button size="xs" variant="ghost" icon={Bug} disabled={!!noReport} title={noReport || undefined} onClick={() => report(e)}>
            Report broken…
          </Button>
        )}
      </motion.div>
    </div>
  );
}

// Diagram geometry, in px.
const W = 136;
const H = 34;
const GX = 40;
const GY = 10;

/** The template's services as small nodes; an arrow from each service to what it depends on. */
function Diagram({ e }: { e: HubEntry }) {
  const services = (e.services ?? []).filter((s) => s.kind !== "volume");
  const { nodes, edges, cols, rows } = diagramLayout(services);
  const at = new Map(nodes.map((n) => [n.s.key, { x: n.col * (W + GX), y: n.row * (H + GY) }]));
  const width = cols * (W + GX) - GX;
  const height = rows * (H + GY) - GY;
  const extras = [
    ...(e.volumes ? [{ icon: HardDrive, text: `${e.volumes} volume${e.volumes === 1 ? "" : "s"}` }] : []),
    ...(e.buckets ? [{ icon: Package, text: `${e.buckets} bucket${e.buckets === 1 ? "" : "s"}` }] : []),
  ];
  if (!services.length) return <p className="text-xs text-fg-subtle">{e.broken ? "Unknown until it loads." : "No services."}</p>;
  return (
    <div className="flex flex-col gap-2">
      <div className="overflow-x-auto rounded-md bg-canvas/60 p-3 shadow-[0_0_0_1px_var(--color-line)]">
        <div className="relative" style={{ width, height }}>
          <svg aria-hidden className="pointer-events-none absolute inset-0 overflow-visible text-fg-subtle" width={width} height={height}>
            <defs>
              <marker id="k-hub-arrow" viewBox="0 0 8 8" refX="7" refY="4" markerWidth="7" markerHeight="7" orient="auto-start-reverse">
                <path d="M0 0 L8 4 L0 8 z" fill="currentColor" />
              </marker>
            </defs>
            {edges.map(({ from, to }) => {
              const a = at.get(from)!;
              const b = at.get(to)!;
              const x1 = a.x + W;
              const y1 = a.y + H / 2;
              const x2 = b.x - 2;
              const y2 = b.y + H / 2;
              const mx = (x1 + x2) / 2;
              return <path key={`${from}>${to}`} d={`M${x1} ${y1} C${mx} ${y1} ${mx} ${y2} ${x2} ${y2}`} fill="none" stroke="currentColor" strokeWidth={1.25} markerEnd="url(#k-hub-arrow)" />;
            })}
          </svg>
          <AnimatePresence initial={false}>
            {nodes.map((n, k) => {
              const p = at.get(n.s.key)!;
              return (
                <motion.div
                  key={n.s.key}
                  initial={{ opacity: 0, scale: 0.95 }}
                  animate={{ opacity: 1, scale: 1 }}
                  transition={{ duration: 0.2, delay: k * 0.03, ease: [0.23, 1, 0.32, 1] }}
                  className="absolute flex items-center gap-2 rounded-md bg-surface-2 px-2 shadow-[0_0_0_1px_var(--color-line)]"
                  style={{ left: p.x, top: p.y, width: W, height: H }}
                  title={[n.s.image, n.s.when && `Only when ${n.s.when}`, n.s.public && "Gets a public address"].filter(Boolean).join("\n") || undefined}
                >
                  <NodeIcon icon={n.s.icon} name={n.s.name} size={18} />
                  <span className="min-w-0 flex-1 truncate text-xs text-fg">{n.s.name}</span>
                  {n.s.public && <Globe aria-label="Public" size={11} className="shrink-0 text-accent" />}
                </motion.div>
              );
            })}
          </AnimatePresence>
        </div>
      </div>
      {extras.length > 0 && (
        <div className="flex gap-3 text-2xs text-fg-subtle">
          {extras.map((x) => (
            <span key={x.text} className="flex items-center gap-1">
              <x.icon aria-hidden size={11} /> {x.text}
            </span>
          ))}
        </div>
      )}
    </div>
  );
}

/** A link to an id the hub doesn't have: what happened, why it might be, and the close matches that fix it. */
function NotFound({ id, list, onPick, onBrowse }: { id: string; list: HubEntry[]; onPick(e: HubEntry): void; onBrowse(): void }) {
  const n = useSetting("ui.templates.hub_close_matches");
  const near = closeMatches(list, id, n);
  return (
    <div className="flex flex-col gap-4" data-testid="TestUnknownTemplate">
      <div className="flex items-start gap-3">
        <div className="grid size-10 shrink-0 place-items-center rounded-md bg-surface-2 text-fg-muted shadow-pop">
          <SearchX size={18} strokeWidth={1.75} aria-hidden />
        </div>
        <div className="flex flex-col gap-1 text-[13px] text-pretty">
          <p className="text-fg">
            No template has the id <span className="font-mono">{id}</span>.
          </p>
          <p className="text-fg-muted">It may have been renamed or removed, or it is a private template of a workspace you aren't a member of.</p>
          <p className="text-fg-muted">{near.length ? "Pick one of these close matches, or browse them all." : "Browse them all to find the one you meant."}</p>
        </div>
      </div>
      {near.length > 0 && (
        <ul className="flex flex-col gap-1.5" aria-label="Close matches">
          {near.map((e) => (
            <li key={`${e.workspaceId ?? ""}/${e.id}`}>
              <button
                type="button"
                onClick={() => onPick(e)}
                className="k-ring flex w-full cursor-default items-center gap-2.5 rounded-md bg-surface-2 p-2.5 text-left shadow-[0_0_0_1px_var(--color-line)] transition-[background-color,box-shadow,scale] duration-150 ease-out hover:shadow-[0_0_0_1px_var(--color-line-strong)] active:scale-[0.99]"
              >
                <NodeIcon icon={templateIcon(e)} name={e.title} size={24} />
                <span className="min-w-0 flex-1">
                  <span className="block truncate text-[13px] text-fg">{e.title}</span>
                  <span className="block truncate font-mono text-2xs text-fg-subtle">{e.id}</span>
                </span>
                <ArrowUpRight size={13} aria-hidden className="text-fg-subtle" />
              </button>
            </li>
          ))}
        </ul>
      )}
      <div>
        <Button size="sm" onClick={onBrowse}>
          Browse all templates
        </Button>
      </div>
    </div>
  );
}
