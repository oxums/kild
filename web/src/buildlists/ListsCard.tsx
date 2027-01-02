// Settings › Builds: the build lists (D493). First which one builds here go by
// and where the next one would run, then the lists: who shares the builds, how
// the next one is picked, and who comes after them. Nothing at all while there
// is one machine. ./ListSheet makes and changes them.
//
// Research: Buildkite's queues and GitLab's runner tags (a job that fits no
// machine waits without a word: here a list that cannot build says so), Nomad's
// node pools (a default one that is always there), NN/g on confirmation (name
// what is affected).
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { ArrowRight, Braces, Check, ChevronDown, Copy, CopyPlus, ListOrdered, Pencil, Plus, TerminalSquare, Trash2, TriangleAlert } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { lazy, Suspense, useState } from "react";
import { projectsQuery } from "@/api/queries";
import { Reveal } from "@/forms/widgets/common";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { copy } from "@/panel/ops";
import { parseScope, type ScopeRef } from "@/settings/links";
import { resetSetting, writeSetting } from "@/settings/screen-write";
import { errText } from "@/traces/http";
import { Button, IconButton } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { useContextMenu } from "@/ui/context-menu";
import { Select } from "@/ui/select";
import { toast } from "@/ui/toast";
import { Tip } from "@/ui/tooltip";
import { blk, buildListsApi, LIST_KEY, useBuildLists, useWhere, type At, type BuildListsView, type BuildListView, type BuildMachineOption } from "./api";
import { commandOf, draftOf, freeName, machineOf, strategyTitle, usedBy, type Draft } from "./logic";
import { WhereLine } from "./parts";

const ListSheet = lazy(() => import("./ListSheet").then((m) => ({ default: m.ListSheet })));

/** What the sheet has open: a list to change, or a new one. */
export interface Editing {
  seq: number;
  open: boolean;
  edit?: BuildListView;
  from?: Draft;
}

const ABOVE: Record<string, string> = { workspace: "As this Kild", project: "As its workspace", environment: "As its project" };
const HERE: Record<string, string> = { instance: "Everything here", workspace: "This workspace", project: "This project", environment: "This environment" };

export function ListsCard({ scope, focus }: { scope?: string; focus?: ReadonlySet<string> }) {
  const asked = parseScope(scope);
  const ref: ScopeRef = !asked || asked.scope === "user" ? { scope: "instance" } : asked; // nobody has lists of their own
  const env = useQuery({ ...projectsQuery, enabled: ref.scope === "environment", select: (d) => d.environments.find((e) => e.id === ref.id)?.projectId });
  const at: At = ref.scope === "environment" ? { environmentId: ref.id, projectId: env.data } : ref.scope === "project" ? { projectId: ref.id } : ref.scope === "workspace" ? { workspaceId: ref.id } : {};
  const q = useBuildLists(at, true, ref.scope !== "environment" || !!env.data);
  const v = q.data;
  const used = v?.items.find((l) => l.default);
  const shown = !!v && (v.offered || v.items.length > 1 || !!used?.revision);
  const where = useWhere(shown && used ? { list: draftOf(used), id: used.id, workspaceId: v.places.find((p) => p.scope === "workspace")?.scopeId } : undefined);
  if (!v && q.error)
    return (
      <div id={LIST_KEY} role="alert" className="flex items-start gap-2 border-t border-line px-4 py-3 text-xs text-danger">
        <TriangleAlert size={13} aria-hidden className="mt-0.5 shrink-0" />
        <span className="min-w-0 flex-1 text-pretty">{errText(q.error)}</span>
        <Button size="xs" onClick={() => void q.refetch()}>
          Try again
        </Button>
      </div>
    );
  if (!shown) return null; // one machine: there is nothing to choose
  return <Card v={v} at={at} here={ref} used={used} where={where} focused={!!focus?.has(LIST_KEY)} />;
}

function Card({ v, at, here, used, where, focused }: { v: BuildListsView; at: At; here: ScopeRef; used?: BuildListView; where: ReturnType<typeof useWhere>; focused: boolean }) {
  const qc = useQueryClient();
  const spring = useSpring("snappy");
  const [ui, setUi] = useState<Editing | null>(null);
  const places = v.places.filter((p) => p.manage);
  const denied = places.length ? false : "Only people who manage this Kild or the workspace can add one";
  const edit = (e: Omit<Editing, "seq" | "open">) => setUi((u) => ({ ...e, seq: (u?.seq ?? 0) + 1, open: true }));
  const name = (id: string) => v.items.find((l) => l.id === id)?.name ?? id;
  const use = async (id: string) => {
    const ok = id ? await writeSetting(LIST_KEY, id, undefined, here) : await resetSetting(LIST_KEY, here);
    if (ok) await qc.invalidateQueries({ queryKey: blk.all });
  };
  const add = () => edit({ from: { name: "", everyMachine: false, pool: [], strategy: "auto", fallbacks: [], scope: places[0]!.scope, scopeId: places[0]!.scopeId } });
  return (
    <section aria-labelledby="k-build-lists" className="flex flex-col border-t border-line">
      <div id={LIST_KEY} className={cn("flex flex-wrap items-center gap-x-3 gap-y-2 px-4 pt-3 pb-2", focused && "rounded-md shadow-[inset_0_0_0_2px_color-mix(in_oklab,var(--color-accent),transparent_60%)]")}>
        <div className="min-w-48 flex-1">
          <h3 id="k-build-lists" className="text-[13px] font-medium text-fg">Build list</h3>
          <p className="text-2xs leading-4 text-pretty text-fg-subtle">{HERE[here.scope] ?? "Everything here"} builds on the machines of this list, unless something chose its own.</p>
        </div>
        <Select
          aria-label="Build list"
          className="w-56 max-sm:w-full"
          value={here.scope === "instance" ? (used?.id ?? "default") : v.set && used ? used.id : ""}
          onChange={(id) => void use(here.scope === "instance" && id === "default" ? "" : id)}
          items={[...(here.scope === "instance" ? [] : [{ value: "", label: `${ABOVE[here.scope] ?? "Inherited"}: ${name(v.inheritedId)}` }]), ...v.items.map((l) => ({ value: l.id, label: l.name }))]}
        />
      </div>
      <WhereLine where={where.data} error={where.error} busy={where.isPlaceholderData} className="mx-4 my-2" />
      <ul aria-label="Build lists" className="flex flex-col py-1">
        <AnimatePresence initial={false}>
          {v.items.map((l) => (
            <motion.li key={l.id} layout="position" initial={{ opacity: 0, scale: 0.98 }} animate={{ opacity: 1, scale: 1 }} exit={{ opacity: 0, scale: 0.98 }} transition={spring}>
              <Row l={l} v={v} inherited={here.scope !== "instance" && !v.set} onUse={() => void use(l.id)} onEdit={() => edit({ edit: l })} onCopy={() => edit({ from: { ...draftOf(l), name: freeName(`Copy of ${l.name}`, v.items.map((x) => x.name)), ...(places.some((p) => p.scope === l.scope) ? {} : { scope: places[0]?.scope, scopeId: places[0]?.scopeId }) } })} denied={denied} />
            </motion.li>
          ))}
        </AnimatePresence>
      </ul>
      <div className="flex min-h-11 items-center justify-end border-t border-line px-4 py-2">
        <Button size="xs" icon={Plus} disabled={!!denied} title={denied || undefined} onClick={add}>
          New list
        </Button>
      </div>
      <Suspense fallback={null}>{ui && <ListSheet key={ui.seq} ui={ui} v={v} at={at} onClose={() => setUi((u) => (u?.seq === ui.seq ? { ...u, open: false } : u))} />}</Suspense>
    </section>
  );
}

function Row({ l, v, inherited, denied, onUse, onEdit, onCopy }: { l: BuildListView; v: BuildListsView; inherited: boolean; denied: string | false; onUse(): void; onEdit(): void; onCopy(): void }) {
  const qc = useQueryClient();
  const [open, setOpen] = useState(false);
  const manage = !!v.places.find((p) => p.scope === l.scope && (p.scopeId ?? "") === (l.scopeId ?? ""))?.manage;
  const no = manage ? false : `Only people who manage ${l.scope === "instance" ? "this Kild" : l.place} can change this list`;
  const uses = usedBy(l);
  const builtin = l.id === "default";
  const remove = async () => {
    const body = builtin
      ? "It is every machine that may build again, with the server last. That counts for everything that uses it."
      : [uses && `${uses} chose it, and go by the list they inherit then.`, l.default && "Builds here go by the list they inherit then.", !uses && !l.default && "Nothing uses it."].filter(Boolean).join(" ");
    if (!(await confirm({ title: builtin ? "Reset the list Default?" : `Delete the build list ${l.name}?`, body, confirmLabel: builtin ? "Reset list" : "Delete list", danger: true }))) return;
    try {
      await buildListsApi.remove(l.id, true);
      toast({ tone: "success", title: builtin ? "Default is as it was at first" : `${l.name} is deleted` });
    } catch (e) {
      toast({ tone: "danger", title: `Couldn't ${builtin ? "reset" : "delete"} ${l.name}`, description: errText(e) });
    }
    await qc.invalidateQueries({ queryKey: blk.all });
  };
  const menu = useContextMenu(() => [
    { kind: "item", label: "Use it here", icon: Check, checked: l.default && !inherited, disabled: l.default && !inherited && "Builds here go by it", onSelect: onUse },
    { kind: "item", label: "Change…", icon: Pencil, disabled: no, onSelect: onEdit },
    { kind: "item", label: "Duplicate…", icon: CopyPlus, disabled: denied, onSelect: onCopy },
    { kind: "item", label: open ? "Hide who uses it" : "Show who uses it", icon: ChevronDown, disabled: !l.uses.length && "Nothing chose it", onSelect: () => setOpen((o) => !o) },
    { kind: "separator" },
    { kind: "item", label: "Copy the command for it", icon: TerminalSquare, onSelect: () => void copy(commandOf(l, v.machines), "the command") },
    { kind: "item", label: "Copy as kild.ts", icon: Braces, onSelect: () => void copy(`config: { buildList: ${JSON.stringify(l.name)} }`, "the line for a service in kild.ts") },
    { kind: "item", label: "Copy its id", icon: Copy, onSelect: () => void copy(l.id, "the id") },
    { kind: "separator" },
    { kind: "item", label: builtin ? "Reset…" : "Delete…", icon: Trash2, danger: true, disabled: no || (builtin && !l.revision && "It is as it was at first"), onSelect: () => void remove() },
  ]);
  return (
    <div className="group px-4 py-2 transition-colors duration-150 hover:bg-tint/[0.03]" onContextMenu={menu}>
      <div className="flex min-h-10 items-start gap-3">
        <span aria-hidden className="grid size-7 shrink-0 place-items-center rounded-md bg-surface-3 text-fg-muted">
          <ListOrdered size={15} strokeWidth={1.9} />
        </span>
        <div className="min-w-0 flex-1">
          <div className="flex min-w-0 items-center gap-2">
            <span className="truncate text-[13px] text-fg" title={l.name}>{l.name}</span>
            {v.places.length > 1 && <Pill>{l.place}</Pill>}
            {l.default && <Pill accent>Used here</Pill>}
          </div>
          <div className="mt-0.5 flex flex-wrap items-center gap-x-1.5 gap-y-1 text-2xs leading-4 text-fg-subtle">
            {l.everyMachine ? <span className={l.fallbacks.length ? undefined : DOT}>Every machine</span> : l.pool.map((id) => <Machine key={id} m={machineOf(v.machines, id)} />)}
            {l.fallbacks.map((id) => (
              <span key={id} className="inline-flex items-center gap-1.5">
                <ArrowRight size={10} aria-hidden /> <span className="sr-only">then</span>
                <Machine m={machineOf(v.machines, id)} />
              </span>
            ))}
            <span className={DOT}>{strategyTitle(l.strategy)}</span>
            {l.cache !== "keep" && <span className={DOT}>{l.cache === "share" ? "Cache shared" : "Cache cleared"}</span>}
            {uses && (
              <button type="button" disabled={!l.uses.length} aria-expanded={open} onClick={() => setOpen((o) => !o)} className="k-ring inline-flex items-center gap-0.5 rounded-xs transition-[color,scale] duration-150 ease-out hover:not-disabled:text-fg active:not-disabled:scale-[0.97]">
                {uses}
                {l.uses.length > 0 && <ChevronDown size={11} aria-hidden className={cn("transition-[rotate] duration-[calc(200ms*var(--k-dur,1))] ease-out", open && "rotate-180")} />}
              </button>
            )}
          </div>
        </div>
        {manage && (
          <span className="flex gap-0.5 opacity-0 transition-opacity duration-[calc(160ms*var(--k-dur,1))] ease-out group-focus-within:opacity-100 group-hover:opacity-100 [@media(hover:none)]:opacity-100">
            <IconButton label={`Change ${l.name}`} size="icon-sm" icon={Pencil} onClick={onEdit} />
            {!builtin && <IconButton label={`Delete ${l.name}`} size="icon-sm" icon={Trash2} onClick={remove} />}
          </span>
        )}
      </div>
      {l.warning && (
        <p className="mt-1 flex gap-1.5 pl-10 text-2xs leading-4 text-pretty text-warning">
          <TriangleAlert size={11} aria-hidden className="mt-0.5 shrink-0" />
          <span>{l.warning}.</span>
        </p>
      )}
      <Reveal show={open && l.uses.length > 0}>
        <ul aria-label={`What uses ${l.name}`} className="flex max-h-56 flex-col overflow-y-auto pt-1 pl-10 text-2xs leading-6 text-fg-muted">
          {l.uses.map((u) => (
            <li key={u.kind + u.id + (u.environmentId ?? "")} className="truncate">
              <span className="text-fg">{u.name}</span> <span className="text-fg-subtle">{[u.kind, u.kind !== "project" && u.projectName, u.kind === "service" && u.environmentName].filter(Boolean).join(", ")}</span>
            </li>
          ))}
        </ul>
      </Reveal>
    </div>
  );
}

/** A dot after it, unless it is the last one of its line of facts. */
const DOT = "not-last:after:ml-1.5 not-last:after:content-['·']";

const Pill = ({ children, accent }: { children: string; accent?: boolean }) => (
  <span className={cn("max-w-40 shrink-0 truncate rounded-full px-1.5 text-2xs leading-4", accent ? "bg-accent/14 font-medium text-accent" : "bg-tint/[0.07] text-fg-muted")} title={children}>
    {children}
  </span>
);

/** A machine of a list. One that builds nothing now is struck through, with the reason in its tip. */
function Machine({ m }: { m: BuildMachineOption }) {
  const out = !m.builds || !m.usable;
  const chip = <span className={cn("max-w-40 truncate rounded-xs bg-tint/[0.06] px-1.5 font-mono", out ? "text-fg-subtle line-through decoration-fg-subtle/60" : "text-fg-muted")}>{m.name}</span>;
  return out ? <Tip content={m.reason || "It builds nothing now"}>{chip}</Tip> : chip;
}
