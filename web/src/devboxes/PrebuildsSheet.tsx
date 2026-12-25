// Prebuilds (D212): the branches set up on every push (clone, features,
// onCreateCommand and updateContentCommand, with no one's secrets) and kept
// as snapshots, so a new dev box of that branch starts in seconds. Branch
// targets are saved as you add or remove them; Run now prebuilds a branch's
// newest commit (a running one of the same branch is cancelled: the newest
// wins). Below, the prebuilds with their state; open one for its log.
// Research: GitHub Codespaces prebuild configurations (branch triggers,
// "Run" on demand, the prebuild log), Gitpod prebuilds (newest push wins).
import { ChevronRight, Hammer, Play, Plus, Trash2 } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useQuery } from "@tanstack/react-query";
import { useState, type ReactNode } from "react";
import { projectsQuery } from "@/api/queries";
import { repoOf } from "@/coding/logic";
import { ago } from "@/lib/format";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { errText } from "@/traces/http";
import { Button, IconButton } from "@/ui/button";
import { Sheet } from "@/ui/dialog";
import { confirm } from "@/ui/confirm";
import { EmptyState } from "@/ui/empty-state";
import { Field, Input } from "@/ui/input";
import { Select } from "@/ui/select";
import { Skeleton } from "@/ui/skeleton";
import { SpinnerClassic, SpinnerScan } from "@/ui/spinners";
import { toast } from "@/ui/toast";
import { Truncated } from "@/ui/tooltip";
import { devboxesApi, type Prebuild, type PrebuildConfig, type PrebuildTarget } from "./api";
import { branchOk, stepLabel } from "./logic";
import { ErrorText, LogLines } from "./parts";
import { putPrebuild, putPrebuildSettings, useDevboxPrebuilds, usePrebuild } from "./queries";

const FIRST = "-";
const key = (t: PrebuildTarget) => `${t.repository}@${t.branch}`;

export function PrebuildsSheet({ projectId, open, onOpenChange }: { projectId: string; open: boolean; onOpenChange(o: boolean): void }) {
  const q = useDevboxPrebuilds(projectId);
  return (
    <Sheet
      open={open}
      onOpenChange={onOpenChange}
      title="Prebuilds"
      description="Branches set up ahead on every push and kept as snapshots, so a new dev box of that branch starts in seconds instead of minutes."
    >
      {q.isPending ? (
        <div className="flex flex-col gap-2" aria-busy>
          <Skeleton className="h-8 rounded-md" />
          <Skeleton className="h-24 rounded-md" />
        </div>
      ) : q.error ? (
        <EmptyState icon={Hammer} title="Couldn't load prebuilds" body={errText(q.error)} action={<Button size="sm" onClick={() => q.refetch()}>Try again</Button>} />
      ) : (
        <div className="flex flex-col gap-6">
          <Targets projectId={projectId} settings={q.data.settings} />
          <List items={q.data.items} />
        </div>
      )}
    </Sheet>
  );
}

function Targets({ projectId, settings }: { projectId: string; settings: PrebuildConfig }) {
  const spring = useSpring("snappy");
  const envs = useQuery({ ...projectsQuery, select: (d) => d.environments.filter((e) => e.projectId === projectId) }).data ?? [];
  const [repo, setRepo] = useState("");
  const [branch, setBranch] = useState("");
  const [error, setError] = useState<ReactNode>(null);
  const targets = settings.targets ?? [];

  const save = (next: PrebuildConfig, done: string) =>
    toast.promise(devboxesApi.setPrebuilds(projectId, next), {
      loading: "Saving prebuilds…",
      success: (c) => (putPrebuildSettings(projectId, c), { title: done }),
      error: "Couldn't save prebuilds",
    });

  const add = async () => {
    setError(null);
    const t = { repository: repoOf(repo), branch: branch.trim() };
    if (!t.repository.includes("/")) return setError("Give the repository as owner/name, for example acme/web.");
    if (!t.branch || !branchOk(t.branch)) return setError("Give the branch to prebuild, like main.");
    if (targets.some((x) => key(x) === key(t))) return setError(`${key(t)} is already prebuilt.`);
    try {
      await save({ ...settings, targets: [...targets, t] }, `${key(t)} is prebuilt on every push`);
      setBranch("");
    } catch (e) {
      setError(<ErrorText error={e} />);
    }
  };

  const drop = async (t: PrebuildTarget) => {
    const ok = await confirm({
      title: `Stop prebuilding ${key(t)}?`,
      body: "Its finished prebuilds are deleted too, so new dev boxes of that branch set themselves up from the start. Dev boxes already made keep working.",
      confirmLabel: "Stop prebuilding",
      danger: true,
    });
    if (ok) await save({ ...settings, targets: targets.filter((x) => key(x) !== key(t)) }, `${key(t)} is no longer prebuilt`);
  };

  const run = (t: PrebuildTarget) =>
    toast.promise(devboxesApi.runPrebuild(projectId, t), {
      loading: `Prebuilding ${key(t)}…`,
      success: (p) => (putPrebuild(projectId, p), { title: `Prebuilding ${key(t)}`, description: "Its newest commit. It shows below as it builds." }),
      error: `Couldn't prebuild ${key(t)}`,
    });

  return (
    <section className="flex flex-col gap-3">
      <Field label="Runs in" hint="Dev boxes in this environment start from its prebuilds.">
        <Select
          aria-label="Environment prebuilds run in"
          value={settings.environmentId || FIRST}
          onChange={(v) => void save({ ...settings, environmentId: v === FIRST ? undefined : v }, "Prebuild environment saved").catch(() => {})}
          items={[{ value: FIRST, label: `The first one${envs[0] ? ` (${envs[0].name})` : ""}` }, ...envs.map((e) => ({ value: e.id, label: e.name }))]}
        />
      </Field>
      <div className="flex flex-col gap-1.5">
        <span className="text-xs font-medium text-fg-muted">Branches</span>
        {targets.length === 0 && <p className="text-[13px] text-fg-subtle">None yet. Add the branches people start dev boxes from, usually main.</p>}
        <ul className="flex flex-col gap-1">
          <AnimatePresence initial={false}>
            {targets.map((t) => (
              <motion.li
                key={key(t)}
                layout="position"
                initial={{ opacity: 0, scale: 0.97 }}
                animate={{ opacity: 1, scale: 1 }}
                exit={{ opacity: 0, scale: 0.97 }}
                transition={spring}
                className="flex h-9 items-center gap-2 rounded-md bg-surface-2 pr-1 pl-3 text-[13px] shadow-[inset_0_0_0_1px_var(--color-line)]"
              >
                <Truncated className="min-w-0 flex-1 font-mono">{key(t)}</Truncated>
                <Button size="xs" icon={Play} onClick={() => run(t).catch(() => {})}>
                  Run now
                </Button>
                <IconButton
                  label={`Stop prebuilding ${key(t)}`}
                  size="icon-sm"
                  variant="ghost"
                  icon={Trash2}
                  onClick={() => drop(t).catch(() => {})}
                />
              </motion.li>
            ))}
          </AnimatePresence>
        </ul>
        <form
          className="mt-1 grid grid-cols-[1fr_8rem_auto] items-start gap-2"
          onSubmit={(e) => {
            e.preventDefault();
            void add();
          }}
        >
          <Input aria-label="Repository" mono spellCheck={false} value={repo} placeholder="acme/web" onChange={(e) => setRepo(e.target.value)} />
          <Input aria-label="Branch" mono spellCheck={false} value={branch} placeholder="main" onChange={(e) => setBranch(e.target.value)} />
          <Button size="md" icon={Plus} type="button" onClick={add}>
            Add
          </Button>
          <button type="submit" hidden aria-label="Add" />
        </form>
        <div role="alert" className="min-h-4 text-2xs leading-4 text-pretty text-danger">
          {error}
        </div>
      </div>
    </section>
  );
}

const stateText: Record<Prebuild["state"], string> = { building: "Building", ready: "Ready", failed: "Failed" };
const stateCls: Record<Prebuild["state"], string> = { building: "text-building", ready: "text-live", failed: "text-crashed" };

function List({ items }: { items: Prebuild[] }) {
  const [open, setOpen] = useState<string | null>(null);
  const spring = useSpring("snappy");
  return (
    <section className="flex flex-col gap-1.5">
      <span className="text-xs font-medium text-fg-muted">Prebuilds</span>
      {items.length === 0 ? (
        <p className="text-[13px] text-fg-subtle">None yet. They appear here on the next push to a branch above, or with Run now.</p>
      ) : (
        <ul className="flex flex-col gap-1">
          <AnimatePresence initial={false}>
            {items.map((p) => (
              <motion.li key={p.id} layout="position" initial={{ opacity: 0, scale: 0.97 }} animate={{ opacity: 1, scale: 1 }} exit={{ opacity: 0, scale: 0.97 }} transition={spring}>
                <button
                  type="button"
                  aria-expanded={open === p.id}
                  onClick={() => setOpen(open === p.id ? null : p.id)}
                  className="flex w-full items-center gap-2.5 rounded-md px-2.5 py-2 text-left outline-none transition-[background-color,scale] duration-[calc(160ms*var(--k-dur,1))] ease-out hover:bg-tint/[0.04] active:scale-[0.98] focus-visible:ring-2 focus-visible:ring-accent"
                >
                  <span className="grid size-3.5 shrink-0 place-items-center">
                    {p.state === "building" ? <SpinnerClassic size={14} className="text-building" /> : <span className={cn("size-1.5 rounded-full bg-current", stateCls[p.state])} />}
                  </span>
                  <span className="min-w-0 flex-1">
                    <span className="flex gap-2 font-mono text-[13px] text-fg">
                      <Truncated className="min-w-0">
                        {p.repository}@{p.branch}
                      </Truncated>
                      {p.commit && <span className="shrink-0 text-fg-subtle">{p.commit.slice(0, 7)}</span>}
                    </span>
                    <Truncated className="block text-2xs text-fg-subtle">{p.message || stepLabel(p.step) || " "}</Truncated>
                  </span>
                  <span className="flex w-20 shrink-0 flex-col items-end text-2xs leading-4">
                    <span className={stateCls[p.state]}>{stateText[p.state]}</span>
                    <span className="text-fg-subtle tabular-nums">{ago(p.createdAt)}</span>
                  </span>
                  <ChevronRight size={14} className={cn("shrink-0 text-fg-subtle transition-[rotate] duration-[calc(200ms*var(--k-dur,1))] ease-out", open === p.id && "rotate-90")} />
                </button>
                {open === p.id && <PrebuildLog id={p.id} />}
              </motion.li>
            ))}
          </AnimatePresence>
        </ul>
      )}
    </section>
  );
}

function PrebuildLog({ id }: { id: string }) {
  const q = usePrebuild(id);
  return (
    <div className="k-rise relative mx-2.5 mb-2">
      <span className="absolute top-2 right-2 grid size-3.5 place-items-center" aria-hidden={!q.isFetching}>
        {q.isFetching && <SpinnerScan size={14} className="text-fg-subtle" />}
      </span>
      {q.error ? (
        <p role="alert" className="rounded-md bg-danger/10 px-3 py-2 text-[13px] text-danger">
          <ErrorText error={q.error} />
        </p>
      ) : (
        <pre className="max-h-56 min-h-16 overflow-auto rounded-md bg-surface-2 px-3 py-2 pr-7 font-mono text-2xs leading-[18px] whitespace-pre-wrap text-fg-muted shadow-[inset_0_0_0_1px_var(--color-line)]">
          {q.data ? q.data.log?.length ? <LogLines lines={q.data.log} /> : "Nothing logged yet." : " "}
        </pre>
      )}
    </div>
  );
}
