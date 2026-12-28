// Save as template: an environment's applied services as a template file, in
// three steps and a preview (Railway's "generate template from project",
// Render's blueprints). Steps can be revisited and keep their state; the
// preview is the server's real export, re-requested (debounced by
// ui.templates.export_preview_debounce) whenever the selection, a secret's
// choice or the pin changes, with the last one kept on screen meanwhile.
// Copy, Download and Save wait for the current export when one is on its way.
import { keepPreviousData, useQuery } from "@tanstack/react-query";
import { AlertTriangle, ArrowLeft, ArrowRight, BookmarkPlus, Check, Download, EyeOff, Info } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState, type ReactNode } from "react";
import { ApiError } from "@/api/api";
import { envQuery, useProjects } from "@/api/queries";
import type { ID, Resource } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { router } from "@/app/router";
import { NodeIcon } from "@/canvas/NodeIcon";
import { whole } from "@/data/ha/parts";
import { Problem } from "@/data/parts";
import { Checkbox } from "@/envs/parts";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { errorText } from "@/panel/ops";
import { useSetting } from "@/settings/store";
import { Button } from "@/ui/button";
import { Dialog } from "@/ui/dialog";
import { Field, Input, Textarea } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import { Select } from "@/ui/select";
import { Skeleton } from "@/ui/skeleton";
import { toast } from "@/ui/toast";
import { Tip } from "@/ui/tooltip";
import { templateHubApi } from "../api";
import { categoryLabel } from "../hub/logic";
import { hk } from "../hub/ops";
import { CopyAction, download, YamlView } from "../hub/parts";
import type { ExportInput, ExportNote, ExportResult, PinMode, SecretFinding } from "../hub/types";
import { csv } from "../logic";
import { useDebounced } from "../queries";
import { CHOICE_HINT, CHOICE_LABEL, choiceOf, exportable, exportBody, fileName, idProblem, initialWizard, setId, setTitle, STEPS, stepBlocked, toggleService, unsupportedWhy, WHY_LABEL, type Step, type WizardState } from "./logic";

const exportKey = (envId: ID, body: string) => ["templates", "export", envId, body] as const;

export function SaveTemplateWizard({ envId, open, onClose }: { envId: ID; open: boolean; onClose(): void }) {
  const env = useQuery(envQuery(envId));
  const projects = useProjects().data;
  const project = projects?.projects.find((p) => p.id === env.data?.environment.projectId);
  const envName = env.data?.environment.name ?? "";

  const [st, setSt] = useState<WizardState | null>(null);
  if (!st && env.data) setSt(initialWizard(whole(env.data.resources), env.data.environment.name, project?.name));
  const [step, setStep] = useState<Step>("services");
  const [dir, setDir] = useState<1 | -1>(1);
  const [saveError, setSaveError] = useState<unknown>(null);

  // The export, debounced; the last answer stays on screen while the next loads.
  const body: ExportInput | null = st ? exportBody(st) : null;
  const key = body?.services.length ? JSON.stringify(body) : "";
  const settled = useDebounced(key, useSetting("ui.templates.export_preview_debounce"));
  const pq = useQuery({
    queryKey: exportKey(envId, settled),
    queryFn: ({ signal }) => templateHubApi.exportEnv(envId, JSON.parse(settled) as ExportInput, signal),
    enabled: open && !!settled && settled === key,
    placeholderData: keepPreviousData,
    staleTime: 30_000,
    retry: false,
  });
  const behind = !!key && (settled !== key || pq.isFetching || pq.isPlaceholderData);
  /** The export for exactly the current state: the shown one when current, else it waits for (or starts) that request. */
  const current = (): Promise<ExportResult> =>
    !behind && pq.data ? Promise.resolve(pq.data) : queryClient.fetchQuery({ queryKey: exportKey(envId, key), queryFn: ({ signal }) => templateHubApi.exportEnv(envId, body!, signal), staleTime: 30_000 });

  const go = (to: Step) => {
    if (!st || stepBlocked(to, st)) return;
    const a = STEPS.findIndex((s) => s.id === step);
    const b = STEPS.findIndex((s) => s.id === to);
    setDir(b >= a ? 1 : -1);
    setStep(to);
  };
  const at = STEPS.findIndex((s) => s.id === step);
  const next = STEPS[at + 1];
  const prev = STEPS[at - 1];

  const save = async () => {
    if (!st) return;
    setSaveError(null);
    const ws = project?.workspaceId;
    if (!ws) {
      setSaveError(new ApiError(0, "Can't tell which workspace to save to", "The environment's project hasn't loaded. Wait a moment and save again, or reload the page."));
      return;
    }
    try {
      const r = await current();
      const t = await templateHubApi.privateSave(ws, { source: r.source, ...(st.id && { slug: st.id }), ...(st.title.trim() && { title: st.title.trim() }) });
      await queryClient.invalidateQueries({ queryKey: hk.hub });
      onClose();
      toast({
        title: `Saved “${t.title}” to ${t.workspaceName ?? "the workspace"}`,
        description: t.id !== st.id && st.id ? `Its id is ${t.id}: ${st.id} was taken.` : undefined,
        tone: "success",
        action: { label: "Open in hub", onClick: () => void router.navigate({ to: "/templates/$id", params: { id: t.id } }) },
      });
    } catch (err) {
      setSaveError(err);
    }
  };
  const doDownload = () =>
    current().then(
      (r) => st && download(fileName(st), r.source),
      (err: unknown) => toast({ title: "Couldn't download the template", description: errorText(err), tone: "danger" }),
    );

  const off = pq.error instanceof ApiError && pq.error.code === "feature_off";
  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && onClose()}
      size="lg"
      title={envName ? `Save “${envName}” as a template` : "Save as a template"}
      description="Its applied services as a file you can save to the workspace, share or deploy again. Data and staged changes stay behind; the preview lists anything else left out."
      footer={
        st && (
          <>
            <span className="mr-auto text-2xs text-fg-subtle" aria-live="polite">
              {behind && step !== "services" ? "Updating the preview…" : `${st.services.length} selected`}
            </span>
            {prev && (
              <Button size="sm" variant="ghost" icon={ArrowLeft} onClick={() => go(prev.id)}>
                {prev.title}
              </Button>
            )}
            {next ? (
              <Tip content={stepBlocked(next.id, st) || undefined}>
                <Button size="sm" variant="primary" iconRight={ArrowRight} disabled={!!stepBlocked(next.id, st)} onClick={() => go(next.id)}>
                  Next: {next.title}
                </Button>
              </Tip>
            ) : (
              <>
                <Button size="sm" variant="ghost" icon={Download} disabled={off} onClick={doDownload}>
                  Download
                </Button>
                {!off && <CopyAction text={() => current().then((r) => r.source)} what="the template" />}
                <Button size="sm" variant="primary" icon={BookmarkPlus} disabled={off} onClick={save}>
                  Save to workspace
                </Button>
              </>
            )}
          </>
        )
      }
    >
      {/* oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- ⌘/Ctrl+Enter moves on (or saves) from anywhere in the wizard */}
      <div
        className="flex flex-col gap-3"
        onKeyDown={(e) => {
          if (e.key !== "Enter" || !(e.metaKey || e.ctrlKey) || !st) return;
          e.preventDefault();
          if (next) go(next.id);
          else void save();
        }}
      >
        {env.isError ? (
          <Problem error={env.error} onRetry={() => env.refetch()} />
        ) : !st || !env.data ? (
          <div className="flex h-[440px] flex-col gap-2">
            <Skeleton className="h-9 rounded-md" />
            {Array.from({ length: 6 }, (_, i) => (
              <Skeleton key={i} className="h-10 rounded-md" />
            ))}
          </div>
        ) : (
          <>
            <Stepper step={step} st={st} onGo={go} />
            {off && <Problem error={pq.error} />}
            {/* Fixed height: switching steps never moves the dialog's edges. */}
            <div className="relative h-[400px] overflow-hidden">
              <AnimatePresence initial={false} mode="popLayout" custom={dir}>
                <StepPane key={step} dir={dir}>
                  {step === "services" ? (
                    <ServicesStep st={st} set={setSt} resources={whole(env.data.resources)} omitted={pq.data?.omitted ?? []} />
                  ) : step === "secrets" ? (
                    <SecretsStep st={st} set={setSt} findings={pq.data?.secrets} loading={!pq.data && !pq.error} error={off ? null : pq.error} onRetry={() => pq.refetch()} />
                  ) : step === "images" ? (
                    <ImagesStep st={st} set={setSt} shown={pq.data?.pin} />
                  ) : (
                    <PreviewStep data={pq.data} behind={behind} error={off ? null : pq.error} saveError={saveError} onRetry={() => pq.refetch()} />
                  )}
                </StepPane>
              </AnimatePresence>
            </div>
          </>
        )}
      </div>
    </Dialog>
  );
}

function StepPane({ children, dir }: { children: ReactNode; dir: 1 | -1 }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const off = reduce ? 0 : 28;
  return (
    <motion.div
      initial={{ opacity: 0, x: off * dir, filter: reduce ? "none" : "blur(2px)" }}
      animate={{ opacity: 1, x: 0, filter: "blur(0px)" }}
      exit={{ opacity: 0, x: -off * dir, filter: reduce ? "none" : "blur(2px)", transition: { duration: 0.12 } }}
      transition={spring}
      className="absolute inset-0 overflow-y-auto overscroll-contain px-0.5 pb-1"
    >
      {children}
    </motion.div>
  );
}

/** The steps as a row; any step whose prerequisites hold can be opened, back and forth. */
function Stepper({ step, st, onGo }: { step: Step; st: WizardState; onGo(s: Step): void }) {
  const spring = useSpring("bouncy");
  const at = STEPS.findIndex((s) => s.id === step);
  return (
    <nav aria-label="Steps" className="flex items-center gap-1 rounded-full bg-surface p-0.5 shadow-[0_0_0_1px_var(--color-line)]">
      {STEPS.map((s, i) => {
        const blocked = stepBlocked(s.id, st);
        const on = s.id === step;
        return (
          <Tip key={s.id} content={blocked || undefined}>
            <button
              type="button"
              aria-current={on ? "step" : undefined}
              aria-disabled={!!blocked || undefined}
              onClick={() => onGo(s.id)}
              className={cn(
                "k-ring relative isolate flex h-7 flex-1 cursor-default items-center justify-center gap-1.5 rounded-full text-[13px] transition-[color,scale] duration-150 ease-out active:not-aria-disabled:scale-[0.97]",
                on ? "text-fg" : blocked ? "text-fg-subtle/60" : "text-fg-muted hover:text-fg",
              )}
            >
              {on && <motion.span layoutId="k-export-step" transition={spring} className="absolute inset-0 -z-10 rounded-full bg-surface-3 shadow-[0_0_0_1px_var(--color-line)]" />}
              <span className={cn("grid size-4 place-items-center rounded-full text-[10px] leading-none tabular", i < at ? "bg-accent text-on-accent" : "bg-tint/[0.08]")}>{i < at ? <Check size={10} strokeWidth={3} aria-hidden /> : i + 1}</span>
              {s.title}
            </button>
          </Tip>
        );
      })}
    </nav>
  );
}

// ---------------------------------------------------------------- 1. services

function ServicesStep({ st, set, resources, omitted }: { st: WizardState; set(s: WizardState): void; resources: Resource[]; omitted: ExportNote[] }) {
  const cats = [...new Set(["starter", ...csv(useSetting("ui.templates.categories"))])];
  const order = resources.map((r) => r.id);
  const ok = resources.filter((r) => exportable(r.kind));
  const idErr = idProblem(st.id);
  const sorted = [...ok, ...resources.filter((r) => !exportable(r.kind))];
  return (
    <div className="flex flex-col gap-3">
      <div className="grid grid-cols-2 gap-x-4">
        <Field label="Title" htmlFor="k-export-title" hint="Shown on the hub card">
          <Input id="k-export-title" autoFocus value={st.title} maxLength={100} onChange={(e) => set(setTitle(st, e.target.value))} />
        </Field>
        <Field label="Id" htmlFor="k-export-id" hint={st.idEdited ? "Its address: /templates/<id>" : "Follows the title until you edit it"} error={idErr}>
          <Input id="k-export-id" mono spellCheck={false} value={st.id} maxLength={63} aria-invalid={!!idErr} placeholder="made from the title" onChange={(e) => set(setId(st, e.target.value.toLowerCase()))} />
        </Field>
        <Field label="Description" htmlFor="k-export-desc" className="col-span-2" hint="One or two sentences: what it runs and for whom">
          <Textarea id="k-export-desc" rows={2} maxLength={500} value={st.description} onChange={(e) => set({ ...st, description: e.target.value })} className="max-h-20" />
        </Field>
        <Field label="Category" className="col-span-2">
          <Select aria-label="Category" value={st.category || "starter"} items={cats.map((c) => ({ value: c, label: categoryLabel(c) }))} onChange={(v) => set({ ...st, category: v === "starter" ? "" : v })} className="w-56" />
        </Field>
      </div>
      <div className="flex h-6 items-center gap-2 text-xs text-fg-muted">
        <span className="font-medium">What goes in</span>
        <span className="text-fg-subtle tabular">
          {st.services.length} of {ok.length}
        </span>
        <span className="ml-auto flex gap-1">
          <Button size="xs" variant="ghost" disabled={st.services.length === ok.length} onClick={() => set({ ...st, services: ok.map((r) => r.id) })}>
            Select all
          </Button>
          <Button size="xs" variant="ghost" disabled={!st.services.length} onClick={() => set({ ...st, services: [] })}>
            None
          </Button>
        </span>
      </div>
      {resources.length === 0 ? (
        <p className="rounded-md bg-tint/[0.03] p-4 text-center text-xs text-fg-muted">This environment has no services yet. Add some, deploy them, then save it as a template.</p>
      ) : (
        <ul className="flex flex-col gap-1" aria-label="Resources">
          {sorted.map((r) => {
            const can = exportable(r.kind);
            const on = st.services.includes(r.id);
            return (
              <li key={r.id}>
                <label className={cn("flex min-h-10 items-center gap-2.5 rounded-md px-2.5 py-1.5 transition-[background-color] duration-150", can ? "cursor-default hover:bg-tint/[0.04]" : "opacity-60")}>
                  <Checkbox checked={on} disabled={!can} label={r.name} onChange={() => set(toggleService(st, r.id, order))} />
                  <NodeIcon icon={r.icon} name={r.name} size={20} />
                  <span className="min-w-0 flex-1">
                    <span className="block truncate text-[13px] text-fg">{r.name}</span>
                    {!can && <span className="block text-2xs text-pretty text-fg-subtle">{unsupportedWhy(r, omitted)}</span>}
                  </span>
                  <span className="shrink-0 text-2xs text-fg-subtle">{categoryLabel(r.kind)}</span>
                </label>
              </li>
            );
          })}
        </ul>
      )}
    </div>
  );
}

// ---------------------------------------------------------------- 2. secrets

function SecretsStep({ st, set, findings, loading, error, onRetry }: { st: WizardState; set(s: WizardState): void; findings?: SecretFinding[]; loading: boolean; error: unknown; onRetry(): void }) {
  const spring = useSpring("bouncy");
  if (error) return <Problem error={error} onRetry={onRetry} />;
  if (loading || !findings)
    return (
      <div className="flex flex-col gap-1.5">
        {Array.from({ length: 4 }, (_, i) => (
          <Skeleton key={i} className="h-12 rounded-md" />
        ))}
      </div>
    );
  if (!findings.length)
    return (
      <p className="flex items-start gap-2 rounded-md bg-tint/[0.03] p-3 text-xs text-pretty text-fg-muted">
        <EyeOff aria-hidden size={14} className="mt-px shrink-0" />
        Nothing in what you picked looks secret, so every value goes in as it is. Check them in the preview before you share the file.
      </p>
    );
  return (
    <div className="flex flex-col gap-2">
      <p className="text-xs text-pretty text-fg-muted">For each value that looks secret: make a new one on every deploy, ask whoever deploys it, or keep this one in the file.</p>
      <ul className="flex flex-col gap-1">
        {findings.map((f) => {
          const c = choiceOf(f, st.secrets);
          return (
            <li key={f.key} className="flex flex-col rounded-md bg-tint/[0.025] px-2.5 py-2 shadow-[0_0_0_1px_var(--color-line)]">
              <div className="flex items-center gap-3">
                <div className="min-w-0 flex-1">
                  <div className="flex items-baseline gap-1.5 text-[13px]">
                    {f.resource && <span className="truncate text-fg-muted">{f.resource}</span>}
                    <span className="truncate font-mono text-xs text-fg">{f.name}</span>
                  </div>
                  <div className="text-2xs text-fg-subtle">
                    {WHY_LABEL[f.why] ?? f.why}
                    {f.length ? ` · ${f.length} characters` : ""}
                    {c === "input" && f.input ? ` · asked as ${f.input}` : ""}
                  </div>
                </div>
                <Segmented
                  size="sm"
                  aria-label={`What to do with ${f.name}`}
                  value={c}
                  onChange={(v) => set({ ...st, secrets: { ...st.secrets, [f.key]: v } })}
                  items={f.choices.map((x) => ({ value: x, label: CHOICE_LABEL[x] ?? x, title: CHOICE_HINT[x] }))}
                />
              </div>
              <AnimatePresence initial={false}>
                {c === "keep" && (
                  <motion.p
                    initial={{ height: 0, opacity: 0 }}
                    animate={{ height: "auto", opacity: 1 }}
                    exit={{ height: 0, opacity: 0, transition: { duration: 0.14 } }}
                    transition={spring}
                    className="overflow-hidden text-2xs text-pretty text-warning"
                  >
                    <span className="flex items-start gap-1 pt-1.5">
                      <AlertTriangle aria-hidden size={11} className="mt-px shrink-0" />
                      The value goes into the file as it is: anyone with the template can read it. Choose Generate or Ask the installer to keep it out.
                    </span>
                  </motion.p>
                )}
              </AnimatePresence>
            </li>
          );
        })}
      </ul>
    </div>
  );
}

// ---------------------------------------------------------------- 3. images

function ImagesStep({ st, set, shown }: { st: WizardState; set(s: WizardState): void; shown?: PinMode }) {
  const pin = st.pin ?? shown ?? "tag";
  return (
    <div className="flex flex-col gap-3">
      <Field label="Pin images by">
        <Segmented
          aria-label="Pin images by"
          value={pin}
          onChange={(p) => set({ ...st, pin: p })}
          items={[
            { value: "tag", label: "Tag" },
            { value: "digest", label: "Digest" },
          ]}
        />
      </Field>
      <div className="grid grid-cols-2 gap-3 text-xs text-pretty">
        <div className={cn("rounded-md p-3 shadow-[0_0_0_1px_var(--color-line)] transition-[background-color,box-shadow] duration-150", pin === "tag" && "bg-accent/[0.06] shadow-[0_0_0_1px_color-mix(in_oklab,var(--color-accent)_35%,transparent)]")}>
          <div className="font-mono text-fg">postgres:17</div>
          <p className="mt-1 text-fg-muted">As written. Each deploy pulls what the tag points to then, so it picks up fixes (and changes).</p>
        </div>
        <div className={cn("rounded-md p-3 shadow-[0_0_0_1px_var(--color-line)] transition-[background-color,box-shadow] duration-150", pin === "digest" && "bg-accent/[0.06] shadow-[0_0_0_1px_color-mix(in_oklab,var(--color-accent)_35%,transparent)]")}>
          <div className="truncate font-mono text-fg">postgres@sha256:4f2a…</div>
          <p className="mt-1 text-fg-muted">The exact image running now: every deploy is the same, byte for byte.</p>
        </div>
      </div>
      <p className="flex items-start gap-1.5 text-2xs text-pretty text-fg-subtle">
        <Info aria-hidden size={12} className="mt-px shrink-0" />
        A digest needs a deployed service: one that has never been deployed keeps its tag, and the preview lists it under warnings. Services built from a repository have no image to pin.
      </p>
    </div>
  );
}

// ---------------------------------------------------------------- 4. preview

function PreviewStep({ data, behind, error, saveError, onRetry }: { data?: ExportResult; behind: boolean; error: unknown; saveError: unknown; onRetry(): void }) {
  return (
    <div className="flex flex-col gap-3">
      <AnimatePresence initial={false}>{saveError ? <Problem key="save" error={saveError} /> : null}</AnimatePresence>
      {error ? (
        <Problem error={error} onRetry={onRetry} />
      ) : data ? (
        <YamlView text={data.source} dim={behind} label="The template file" className="h-56" />
      ) : (
        <Skeleton className="h-56 rounded-md" />
      )}
      {data && <Notes title="Warnings" notes={data.warnings} tone="warning" />}
      {data && <Notes title="Not included" notes={data.omitted} tone="muted" />}
    </div>
  );
}

function Notes({ title, notes, tone }: { title: string; notes: ExportNote[]; tone: "warning" | "muted" }) {
  if (!notes.length) return null;
  return (
    <section aria-label={title} className="flex flex-col gap-1">
      <h3 className="text-2xs font-medium text-fg-subtle">
        {title} <span className="tabular">{notes.length}</span>
      </h3>
      <ul className="flex flex-col gap-1">
        {notes.map((n, i) => (
          <li key={`${n.kind}:${n.resourceId ?? ""}:${n.key ?? ""}:${i}`} className="k-rise flex items-start gap-2 rounded-md bg-surface-2/60 px-2.5 py-2 text-xs" style={{ animationDelay: `${Math.min(i, 8) * 24}ms` }}>
            {tone === "warning" ? <AlertTriangle aria-hidden size={13} className="mt-px shrink-0 text-warning" /> : <EyeOff aria-hidden size={13} className="mt-px shrink-0 text-fg-subtle" />}
            <span className="min-w-0 text-pretty">
              {(n.resource || n.key) && (
                <span className="mr-1 font-medium text-fg">
                  {n.resource}
                  {n.key && <span className="ml-1 font-mono text-fg-muted">{n.key}</span>}
                </span>
              )}
              <span className="text-fg-muted">{n.detail}</span>
            </span>
          </li>
        ))}
      </ul>
    </section>
  );
}
