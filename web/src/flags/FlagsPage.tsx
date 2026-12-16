// Feature flags (D100): every platform flag declared in code, its stage and
// value, for the whole instance or one project. A project override wins over
// the instance value; Reset makes the project inherit again. Flags fixed by an
// env var or the config file show what fixes them and can't be flipped here.
// The scope lives in the URL (?project=<id>), so a link opens the same view.
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useNavigate, useSearch } from "@tanstack/react-router";
import { AnimatePresence, motion } from "motion/react";
import { Copy, Ellipsis, Flag as FlagIcon, Lock, RotateCcw, RotateCw, Terminal, ToggleLeft } from "lucide-react";
import { useState } from "react";
import { projectsQuery, sessionQuery } from "@/api/queries";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { copy, errorText } from "@/panel/ops";
import { Button, IconButton } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { DropdownMenu } from "@/ui/dropdown";
import { EmptyState } from "@/ui/empty-state";
import { SearchInput } from "@/ui/input";
import type { MenuEntry } from "@/ui/menu-types";
import { Select } from "@/ui/select";
import { Skeleton } from "@/ui/skeleton";
import { Switch } from "@/ui/switch";
import { toast } from "@/ui/toast";
import { Tip } from "@/ui/tooltip";
import { type Flag, flagCommand, flagsApi, flagsKey, flagSource, type Stage } from "./api";

const INSTANCE = "__instance";

const stageLook: Record<Stage, { label: string; cls: string; tip: string }> = {
  experimental: { label: "Experimental", cls: "bg-warning/12 text-warning", tip: "May change or go away; off by default for a reason." },
  beta: { label: "Beta", cls: "bg-accent/12 text-accent", tip: "Works and is supported; details may still change." },
  stable: { label: "Stable", cls: "bg-tint/[0.06] text-fg-muted", tip: "Here to stay. The flag is a kill switch." },
};

export function FlagsPage() {
  const search = useSearch({ strict: false }) as { project?: string };
  const navigate = useNavigate();
  const projectId = search.project || undefined;
  const isAdmin = useQuery(sessionQuery).data?.user.role !== "user";
  const projects = useQuery(projectsQuery).data?.projects ?? [];
  const { data, isPending, error, refetch } = useQuery({ queryKey: flagsKey(projectId), queryFn: () => flagsApi.list(projectId) });
  const [q, setQ] = useState("");
  const needle = q.trim().toLowerCase();
  const list = (data ?? []).filter((f) => !needle || `${f.title} ${f.key} ${f.description ?? ""} ${f.stage}`.toLowerCase().includes(needle));
  const setScope = (v: string) => void navigate({ to: "/flags", search: v === INSTANCE ? {} : { project: v }, replace: true });

  return (
    <div className="mx-auto flex h-full max-w-3xl flex-col gap-6 overflow-y-auto px-2 pt-6 pb-16">
      <header className="flex items-end justify-between gap-4">
        <div>
          <h1 className="font-display text-2xl font-semibold">Feature flags</h1>
          <p className="text-[13px] text-fg-muted">Turn platform features on or off for the whole instance, or for one project. A project's own setting wins over the instance's.</p>
        </div>
        <div className="flex shrink-0 items-center gap-2">
          <SearchInput value={q} onChange={setQ} placeholder="Filter flags" className="w-44" />
          <Select
            aria-label="Scope"
            className="w-48"
            value={projectId ?? INSTANCE}
            onChange={setScope}
            items={[
              ...(isAdmin ? [{ value: INSTANCE, label: "Whole instance" }] : []),
              ...projects.map((p) => ({ value: p.id, label: p.name, hint: "project" })),
            ]}
          />
        </div>
      </header>
      {isPending ? (
        <div className="flex flex-col gap-2">
          {Array.from({ length: 4 }, (_, i) => (
            <Skeleton key={i} className="h-[68px] rounded-lg" />
          ))}
        </div>
      ) : error ? (
        <EmptyState icon={FlagIcon} title="Couldn't load the flags" body={errorText(error)} action={<Button size="sm" icon={RotateCw} onClick={() => refetch()}>Try again</Button>} />
      ) : list.length === 0 ? (
        <EmptyState icon={FlagIcon} title={needle ? `Nothing matches “${q}”` : "No feature flags"} body={needle ? "Try the flag key, like sandbox.enabled." : "This build declares no flags you can see."} />
      ) : (
        <ul className="flex flex-col gap-2">
          {list.map((f) => (
            <li key={f.key}>
              <FlagRow f={f} projectId={projectId} canInstance={isAdmin} />
            </li>
          ))}
        </ul>
      )}
    </div>
  );
}

function FlagRow({ f, projectId, canInstance }: { f: Flag; projectId?: string; canInstance: boolean }) {
  const qc = useQueryClient();
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const instanceOnly = !!projectId && !f.perProject;
  const blocked = instanceOnly
    ? `${f.title} applies to the whole instance${canInstance ? ": switch to Whole instance to change it" : "; an admin changes it"}`
    : !projectId && f.locked
      ? `Fixed by ${f.locked}: change it there`
      : !projectId && !canInstance
        ? "Only admins change instance values"
        : undefined;
  const overridden = projectId ? f.project !== undefined : f.source === "override";

  const apply = async (p: Promise<Flag>, what: string) => {
    try {
      const next = await p;
      qc.setQueryData<Flag[]>(flagsKey(projectId), (old) => old?.map((x) => (x.key === next.key ? next : x)));
      void qc.invalidateQueries({ queryKey: ["flags"] });
      toast({ title: what, tone: "success", duration: 1800 });
    } catch (e) {
      void qc.invalidateQueries({ queryKey: flagsKey(projectId) });
      toast({ title: `Couldn't change ${f.title}`, description: errorText(e), tone: "danger" });
    }
  };
  const scopeName = projectId ? "this project" : "the instance";
  const set = (on: boolean) => {
    // Optimistic: the switch moves at once; a failure rolls it back via the refetch.
    qc.setQueryData<Flag[]>(flagsKey(projectId), (old) => old?.map((x) => (x.key === f.key ? { ...x, enabled: on, ...(projectId ? { project: on } : { instance: on }) } : x)));
    return apply(flagsApi.set(f.key, on, projectId), `${f.title} ${on ? "on" : "off"} for ${scopeName}`);
  };
  const reset = () => apply(flagsApi.reset(f.key, projectId), projectId ? `${f.title} now follows the instance` : `${f.title} back to its default`);

  const entries = (): MenuEntry[] => [
    { kind: "item", label: f.enabled ? "Turn off" : "Turn on", icon: ToggleLeft, disabled: blocked ?? false, onSelect: () => void set(!f.enabled) },
    { kind: "item", label: projectId ? "Inherit from the instance" : "Reset to default", icon: RotateCcw, disabled: blocked ?? (!overridden && "Nothing to reset: no override here"), onSelect: () => void reset() },
    { kind: "separator" },
    { kind: "item", label: "Copy key", icon: Copy, onSelect: () => void copy(f.key, "key") },
    { kind: "item", label: "Copy CLI command", icon: Terminal, onSelect: () => void copy(flagCommand(f, !f.enabled, projectId), "command") },
  ];
  const menu = useContextMenu(entries);
  const stage = stageLook[f.stage];

  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- every entry is also in the More menu
    <div onContextMenu={menu} className="flex items-center gap-4 rounded-lg bg-surface p-3.5 shadow-[0_0_0_1px_var(--color-line)] transition-shadow duration-150 hover:shadow-[0_0_0_1px_var(--color-line-strong)]">
      <div className="min-w-0 flex-1">
        <div className="flex items-center gap-2">
          <span className="truncate text-[14px] font-medium">{f.title}</span>
          <Tip content={stage.tip}>
            <span className={cn("inline-flex h-5 shrink-0 items-center rounded-full px-1.5 text-[10.5px] font-medium", stage.cls)}>{stage.label}</span>
          </Tip>
          {f.locked && !projectId && (
            <Tip content={`Fixed by ${f.locked}. Unset it to manage this flag here.`}>
              <Lock size={12} className="shrink-0 text-fg-subtle" aria-label="Locked" />
            </Tip>
          )}
        </div>
        {f.description && <p className="mt-0.5 text-[12.5px] text-fg-muted">{f.description}</p>}
        <div className="mt-1 flex items-center gap-2 text-[11px] text-fg-subtle">
          <button type="button" onClick={() => void copy(f.key, "key")} className="font-mono transition-colors hover:text-fg">
            {f.key}
          </button>
          <span>·</span>
          <span>{flagSource(f, projectId)}</span>
          {projectId && f.perProject && f.project !== undefined && <span>(instance: {f.instance ? "on" : "off"})</span>}
          {instanceOnly && <span>· instance only</span>}
        </div>
      </div>
      {/* Fixed-width slot: Reset springs in and out without moving the switch. */}
      <div className="flex w-8 justify-end">
        <AnimatePresence initial={false}>
          {overridden && !blocked && (
            <motion.div key="reset" initial={reduce ? { opacity: 0 } : { opacity: 0, scale: 0.6 }} animate={{ opacity: 1, scale: 1 }} exit={reduce ? { opacity: 0 } : { opacity: 0, scale: 0.6 }} transition={spring}>
              <IconButton label={projectId ? "Inherit from the instance" : "Reset to default"} icon={RotateCcw} size="icon-sm" onClick={reset} />
            </motion.div>
          )}
        </AnimatePresence>
      </div>
      <Tip content={blocked ?? (f.enabled ? `On for ${scopeName} · click to turn off` : `Off for ${scopeName} · click to turn on`)}>
        <span className="relative flex">
          <Switch aria-label={`${f.title} enabled`} checked={f.enabled} disabled={!!blocked} onCheckedChange={(v) => void set(v)} />
        </span>
      </Tip>
      <DropdownMenu align="end" trigger={<IconButton label={`More actions for ${f.title}`} icon={Ellipsis} size="icon-sm" />} entries={entries()} />
    </div>
  );
}
