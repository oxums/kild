// Step 2 of the Add picker: only the fields a type needs, then what Kild
// inferred (name, icon, build plan) before anything is staged.
import { useQuery } from "@tanstack/react-query";
import { AnimatePresence, motion } from "motion/react";
import { AlertCircle, Check, Database, FolderOpen, FolderUp, Hammer, Info, Lock, TriangleAlert } from "lucide-react";
import { useEffect, useState, type DragEvent, type ReactNode } from "react";
import { api, type BuildPlanResult } from "@/api/api";
import { qk } from "@/api/queries";
import { errorText } from "@/panel/ops";
import { alwaysIgnored, pickFolder, prepare, type Folder } from "@/panel/upload";
import { bytes } from "@/lib/format";
import { fromEntry } from "@/lib/pack";
import { SpinnerClassic, SpinnerScan } from "@/ui/spinners";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { getSetting, useSetting } from "@/settings/store";
import { Field, Input, Textarea } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import { Select } from "@/ui/select";
import { Tip } from "@/ui/tooltip";
import { detect, parseCompose, registryLabel, splitImage } from "../detect";
import { canvasHandle } from "../handle";
import { NodeIcon } from "../NodeIcon";
import * as ops from "../ops";
import { freeMountPath, mountPathError } from "../attach";
import { GroupSelect, quotaNote, SizeField } from "../VolumeSize";
import { engines, templates, versionList, type AddTypeId, type EngineId } from "./catalog";
import type { Draft, Plan } from "./plan";

export interface FormProps {
  type: AddTypeId;
  draft: Draft;
  set(patch: Partial<Draft>): void;
  plan: Plan;
  /** Switch to another type with a prefilled patch (the "add it as a database" hint). */
  switchTo(type: AddTypeId, patch: Partial<Draft>): void;
}

/** First field of a form: Backspace on it while empty goes back (Railway, cmdk pages). */
const first = { "data-back": "" } as const;

export function StepForm(p: FormProps) {
  return (
    <div className="flex flex-col gap-1">
      {p.type === "repo" || p.type === "git" ? <RepoForm {...p} /> : null}
      {p.type === "image" ? <ImageForm {...p} /> : null}
      {p.type === "database" ? <DatabaseForm {...p} /> : null}
      {p.type === "compose" ? <ComposeForm {...p} /> : null}
      {p.type === "template" ? <TemplateForm {...p} /> : null}
      {p.type === "volume" ? <VolumeForm {...p} /> : null}
      {p.type === "folder" ? <FolderForm {...p} /> : null}
      {p.type === "empty" ? (
        <Field label="Name" htmlFor="k-add-name" hint="Set its repository or image later, in Settings">
          <Input id="k-add-name" {...first} value={p.draft.name} placeholder="service" onChange={(e) => p.set({ name: e.target.value })} />
        </Field>
      ) : null}
      <PlanCard plan={p.plan} editableName={p.type !== "empty" && p.plan.items.length === 1} draft={p.draft} set={p.set} hideItems={p.type === "compose" && p.plan.items.length > 1} />
    </div>
  );
}

function Soon({ label, phase, icon: I = Lock }: { label: string; phase: string; icon?: typeof Lock }) {
  return (
    <Tip content={phase}>
      <div className="flex h-8 cursor-not-allowed items-center gap-2 rounded-sm px-2.5 text-xs text-fg-subtle shadow-[0_0_0_1px_var(--color-line)]" aria-disabled>
        <I size={13} aria-hidden />
        <span className="flex-1 truncate">{label}</span>
        <span className="text-2xs">{phase}</span>
      </div>
    </Tip>
  );
}

function RepoForm({ type, draft, set }: FormProps) {
  const branch = useSetting("ui.add.default_branch");
  return (
    <>
      <Field label="Repository" htmlFor="k-add-repo" hint={type === "repo" ? "A GitHub URL, or owner/name" : "Any https or ssh Git URL: GitLab, Gitea, Forgejo, Codeberg…"}>
        <Input
          id="k-add-repo"
          {...first}
          mono
          spellCheck={false}
          autoComplete="off"
          value={draft.repo}
          placeholder={type === "repo" ? "github.com/acme/web" : "https://git.example.com/acme/web.git"}
          onChange={(e) => set({ repo: e.target.value })}
        />
      </Field>
      <div className="grid grid-cols-2 gap-3">
        <Field label="Branch" htmlFor="k-add-branch" hint="Pushes to it redeploy (P1)">
          <Input id="k-add-branch" mono spellCheck={false} value={draft.branch} placeholder={branch} onChange={(e) => set({ branch: e.target.value })} />
        </Field>
        <div className="flex flex-col gap-1.5">
          <span className="text-xs font-medium text-fg-muted">Root directory</span>
          <Soon label="/" phase="Arrives in P2" />
        </div>
      </div>
      <BuildPlanCard repo={draft.repo} branch={draft.branch || branch} />
    </>
  );
}

/** The detected build plan (docs/12-ui-ux.md #7): what the first build will do, before anything is staged. */
function BuildPlanCard({ repo, branch }: { repo: string; branch: string }) {
  const spring = useSpring("snappy");
  const d = detect(repo);
  const target = d.kind === "repo" ? d.repo : "";
  const [settled, setSettled] = useState(target);
  useEffect(() => {
    const t = setTimeout(() => setSettled(target), getSetting("ui.add.plan_delay"));
    return () => clearTimeout(t);
  }, [target]);
  const projectId = ops.view(canvasHandle.get()?.envId ?? "")?.environment.projectId ?? "";
  const q = useQuery({
    queryKey: qk.buildPlan(projectId, settled, branch),
    queryFn: () => api.detectBuildPlan({ projectId, repo: settled, branch }),
    enabled: !!settled && !!projectId && settled === target,
    staleTime: 60_000,
    retry: false,
  });
  const show = !!target;
  return (
    <AnimatePresence initial={false}>
      {show && (
        <motion.div key="plan" initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="overflow-hidden">
          <motion.section layout transition={spring} aria-live="polite" className="mt-1 mb-2 rounded-md bg-white/[0.025] p-3 shadow-[0_0_0_1px_var(--color-line)]">
            <h3 className="mb-2 flex items-center gap-1.5 text-xs font-medium text-fg-muted">
              <Hammer size={13} aria-hidden />
              Build plan
              {q.data?.builder && <span className="ml-auto font-mono text-2xs text-fg-subtle">{q.data.builder}</span>}
            </h3>
            {q.error ? (
              <p className="flex gap-1.5 text-xs text-danger">
                <AlertCircle size={13} className="mt-0.5 shrink-0" aria-hidden />
                <span>{errorText(q.error)}</span>
              </p>
            ) : q.data ? (
              <PlanRows r={q.data} />
            ) : (
              <p className="flex items-center gap-2 text-xs text-fg-subtle">
                <SpinnerClassic size={13} />
                Reading {target.replace(/^https?:\/\//, "")} to see how it builds…
              </p>
            )}
          </motion.section>
        </motion.div>
      )}
    </AnimatePresence>
  );
}

function PlanRows({ r }: { r: BuildPlanResult }) {
  if (!r.matched || !r.plan)
    return (
      <div className="flex flex-col gap-1 text-xs text-fg-muted">
        <p className="text-warning">No builder fits this repository yet. You can still add it and pick a builder in Settings.</p>
        {[...r.attempts.filter((a) => a.error).map((a) => `${a.builder}: ${a.error}`), ...r.notes].map((n) => (
          <p key={n} className="font-mono text-2xs text-fg-subtle">
            {n}
          </p>
        ))}
      </div>
    );
  const p = r.plan;
  const rows: [string, string | undefined][] = [
    ["Language", [p.language, p.languageVersion].filter(Boolean).join(" ") || undefined],
    ["Framework", p.framework],
    ["Dockerfile", p.dockerfilePath],
    ["Install", p.install],
    ["Build", p.build],
    ["Start", p.start],
    ["Ports", p.ports.length ? p.ports.join(", ") : undefined],
  ];
  return (
    <div className="flex flex-col gap-2">
      <dl className="grid grid-cols-[auto_1fr] gap-x-3 gap-y-1 text-xs">
        {rows
          .filter((x): x is [string, string] => !!x[1])
          .map(([k, v]) => (
            <div key={k} className="contents">
              <dt className="text-fg-subtle">{k}</dt>
              <dd className="min-w-0 truncate font-mono text-fg" title={v}>
                {v}
              </dd>
            </div>
          ))}
      </dl>
      {p.warnings.map((w) => (
        <p key={w} className="flex gap-1.5 text-2xs text-warning">
          <TriangleAlert size={12} className="mt-px shrink-0" aria-hidden />
          <span>{w}</span>
        </p>
      ))}
      <p className="text-2xs text-fg-subtle">Change any of it in Settings after adding; the first build uses what you save.</p>
    </div>
  );
}

function FolderForm({ draft, set }: FormProps) {
  const [busy, setBusy] = useState(false);
  const [over, setOver] = useState(false);
  const spring = useSpring("bouncy");
  const take = async (f: Folder | null | undefined) => {
    if (!f) return;
    setBusy(true);
    try {
      const { kept, skipped } = await prepare(f);
      set({ folder: { name: f.name, files: kept, skipped } });
    } finally {
      setBusy(false);
    }
  };
  const onDrop = async (e: DragEvent) => {
    e.preventDefault();
    setOver(false);
    const entry = [...e.dataTransfer.items].find((i) => i.kind === "file")?.webkitGetAsEntry();
    if (entry?.isDirectory) await take(await fromEntry(entry as FileSystemDirectoryEntry, alwaysIgnored()));
  };
  const f = draft.folder;
  const size = f ? f.files.reduce((n, x) => n + x.file.size, 0) : 0;
  return (
    <Field label="Folder" hint="Its .gitignore and .kildignore apply, as with kild up. It uploads when you deploy.">
      <motion.button
        type="button"
        {...first}
        onClick={() => void pickFolder().then(take)}
        onDragOver={(e) => {
          e.preventDefault();
          setOver(true);
        }}
        onDragLeave={() => setOver(false)}
        onDrop={(e) => void onDrop(e)}
        animate={{ scale: over ? 1.015 : 1 }}
        transition={spring}
        className={cn(
          "flex h-16 w-full items-center gap-3 rounded-md border border-dashed px-4 text-left text-sm transition-colors duration-150 k-ring",
          over ? "border-accent bg-accent/[0.06]" : "border-line-strong hover:bg-white/[0.03]",
        )}
      >
        {busy ? (
          <>
            <SpinnerScan size={16} />
            <span className="text-fg-muted">Reading the folder…</span>
          </>
        ) : f ? (
          <>
            <FolderOpen size={18} className="shrink-0 text-accent" aria-hidden />
            <span className="min-w-0 flex-1">
              <span className="block truncate font-medium text-fg">{f.name}</span>
              <span className="block truncate text-2xs text-fg-subtle">
                {f.files.length} files, {bytes(size)}
                {f.skipped ? ` · ${f.skipped} left out` : ""} · click to pick another
              </span>
            </span>
          </>
        ) : (
          <>
            <FolderUp size={18} className="shrink-0 text-fg-subtle" aria-hidden />
            <span className="text-fg-muted">Choose a folder, or drop one here</span>
          </>
        )}
      </motion.button>
    </Field>
  );
}

function ImageForm({ draft, set, switchTo }: FormProps) {
  const tag = useSetting("ui.add.default_tag");
  const s = splitImage(draft.image);
  const engine = !s.registry ? engines.find((e) => s.path.replace(/^library\//, "") === e.image) : undefined;
  return (
    <>
      <div className="grid grid-cols-[1fr_9rem] gap-3">
        <Field
          label="Image"
          htmlFor="k-add-image"
          hint={
            engine ? (
              <button type="button" className="text-accent hover:underline" onClick={() => switchTo("database", { engine: engine.id, version: draft.tag || s.tag })}>
                Add {engine.label} as a database instead →
              </button>
            ) : draft.image.trim() ? (
              `From ${registryLabel(s.registry)}`
            ) : (
              "Docker Hub, ghcr.io/…, quay.io/… or your registry's host"
            )
          }
        >
          <Input id="k-add-image" {...first} mono spellCheck={false} autoComplete="off" value={draft.image} placeholder="redis or ghcr.io/acme/api" onChange={(e) => set({ image: e.target.value })} />
        </Field>
        <Field label="Tag" htmlFor="k-add-tag">
          <Input id="k-add-tag" mono spellCheck={false} value={draft.tag} placeholder={s.tag || tag} onChange={(e) => set({ tag: e.target.value })} />
        </Field>
      </div>
      <div className="mb-4">
        <Soon label="Registry credentials for private images" phase="Arrives in P1" />
      </div>
    </>
  );
}

function DatabaseForm({ draft, set }: FormProps) {
  const spring = useSpring("bouncy");
  const e = engines.find((x) => x.id === draft.engine) ?? engines[0]!;
  const offered = versionList(useSetting(e.versions));
  const version = draft.version || offered[0] || "latest";
  const items = [...new Set([...offered, version])].map((v) => ({ value: v, label: `${e.label} ${v}` }));
  return (
    <>
      <fieldset className="grid grid-cols-5 gap-2">
        <legend className="mb-1.5 text-xs font-medium text-fg-muted">Engine</legend>
        {engines.map((x) => {
          const on = x.id === e.id;
          return (
            <label
              key={x.id}
              className={cn(
                "relative flex cursor-default flex-col items-center gap-1.5 rounded-md px-1 py-3 text-xs select-none has-focus-visible:ring-2 has-focus-visible:ring-accent/70",
                "transition-[background-color,scale,color] duration-150 ease-out active:scale-[0.96]",
                on ? "text-fg" : "text-fg-muted hover:bg-surface-2",
              )}
            >
              <input type="radio" name="k-add-engine" className="sr-only" checked={on} data-back={on ? "" : undefined} onChange={() => set({ engine: x.id as EngineId, version: "" })} />
              {on && <motion.span layoutId="k-add-engine" transition={spring} className="absolute inset-0 rounded-md bg-surface-3 shadow-[0_0_0_1px_var(--color-line-strong)]" />}
              <span className="relative">
                <NodeIcon icon={x.icon} name={x.label} size={26} />
              </span>
              <span className="relative w-full truncate text-center">{x.label}</span>
            </label>
          );
        })}
      </fieldset>
      <Field label="Version" className="mt-3">
        <Select aria-label="Version" value={version} items={items} onChange={(v) => set({ version: v })} className="w-full" />
      </Field>
    </>
  );
}

function VolumeForm({ draft, set }: FormProps) {
  const fallback = useSetting("ui.add.volume_size") * 2 ** 30;
  const groupMax = useSetting("ui.add.size_group_max") * 2 ** 30;
  const base = useSetting("ui.canvas.attach.mount_path");
  const spring = useSpring("snappy");
  const envId = canvasHandle.get()?.envId ?? "";
  const v = ops.view(envId);
  const groups = v?.sizeGroups;
  const services = (v?.resources ?? []).filter((r) => r.kind !== "volume" && r.kind !== "bucket").sort((a, b) => a.name.localeCompare(b.name));
  const size = draft.size || fallback;
  const attachItems = [
    { value: "", label: "Nothing yet", description: "Drop it onto a service later" },
    ...services.map((r) => {
      const no = ops.cannotAttach(envId, r.id);
      return { value: r.id, label: r.name, icon: <NodeIcon icon={r.icon} name={r.name} size={16} />, description: no || `${r.volumes.length} attached`, badge: no ? "Full" : undefined, badgeTone: "warn" as const };
    }),
  ];
  const to = services.find((r) => r.id === draft.attachTo);
  const mounts = to?.volumes.map((x) => x.mountPath) ?? [];
  const suggested = freeMountPath(mounts, base);
  const mountError = to && draft.mountPath ? mountPathError(draft.mountPath, mounts, to.name) : undefined;
  const grouped = draft.sizeMode === "group";
  const reveal = { initial: { height: 0, opacity: 0 }, animate: { height: "auto", opacity: 1 }, exit: { height: 0, opacity: 0 }, transition: spring, className: "overflow-hidden" };
  return (
    <>
      <Field label="Name" htmlFor="k-add-name" hint="Shown on its tab under the service">
        <Input id="k-add-name" {...first} mono spellCheck={false} value={draft.name} placeholder="volume" onChange={(e) => set({ name: e.target.value })} />
      </Field>
      <div className="grid grid-cols-2 gap-3">
        <div className="flex flex-col gap-1.5">
          <div className="flex h-4 items-center justify-between">
            <span className="text-xs font-medium text-fg-muted">Size</span>
            <Segmented
              size="sm"
              aria-label="Size mode"
              value={draft.sizeMode}
              onChange={(m) => set({ sizeMode: m, sizeProblem: "", group: m === "group" && !draft.group ? (groups?.[0]?.id ?? "new") : draft.group })}
              items={[
                { value: "own", label: "Own" },
                { value: "group", label: "Shared", disabled: groups ? undefined : "This server doesn't support size groups yet (D48). Update Kild." },
              ]}
            />
          </div>
          {grouped ? (
            <Field hint={groups?.length ? "Volumes in it share its max" : "Make one; others can join it later"}>
              <GroupSelect groups={groups ?? []} value={draft.group} onChange={(g) => set({ group: g, sizeProblem: "" })} />
            </Field>
          ) : (
            <SizeField id="k-add-size" hint="Grows later, never shrinks" value={size} onChange={(b) => set({ size: b })} onProblem={(why) => set({ sizeProblem: why })} />
          )}
        </div>
        <Field label="Attach to" hint={`Up to ${ops.volumeLimit(envId)} volumes a service`}>
          <Select aria-label="Attach to" value={draft.attachTo} items={attachItems} onChange={(id) => set({ attachTo: id, mountPath: "" })} className="w-full" />
        </Field>
      </div>
      <AnimatePresence initial={false}>
        {grouped && draft.group === "new" && (
          <motion.div key="new-group" {...reveal}>
            <div className="grid grid-cols-2 gap-3 pt-0.5">
              <Field label="Group name" htmlFor="k-add-group-name" hint="Other volumes join it by this name">
                <Input id="k-add-group-name" mono spellCheck={false} autoComplete="off" value={draft.groupName} placeholder="media" onChange={(e) => set({ groupName: e.target.value })} />
              </Field>
              <SizeField id="k-add-group-max" label="Group max" hint="All its volumes together" value={draft.groupMax || groupMax} onChange={(b) => set({ groupMax: b })} onProblem={(why) => set({ sizeProblem: why })} />
            </div>
          </motion.div>
        )}
        {grouped && groups && quotaNote(v?.limits?.sharedQuota) && (
          <motion.div key="soft" {...reveal}>
            <p className="mb-3 flex items-center gap-2 text-xs text-fg-subtle">
              <Info size={12} aria-hidden className="shrink-0" />
              {quotaNote(v?.limits?.sharedQuota)}
            </p>
          </motion.div>
        )}
        {to && (
          <motion.div key="mount" {...reveal}>
            <Field label="Mount path" htmlFor="k-add-mount" error={mountError} hint={mountError ? undefined : `Where ${to.name} sees it. Empty uses ${suggested}.`}>
              <Input
                id="k-add-mount"
                mono
                spellCheck={false}
                autoComplete="off"
                value={draft.mountPath}
                placeholder={suggested}
                aria-invalid={!!mountError}
                onChange={(e) => set({ mountPath: e.target.value })}
              />
            </Field>
          </motion.div>
        )}
      </AnimatePresence>
    </>
  );
}

function ComposeForm({ draft, set }: FormProps) {
  const isRun = /^\s*docker\s/.test(draft.text);
  const services = isRun ? [] : parseCompose(draft.text).services;
  const toggle = (name: string) => set({ skip: draft.skip.includes(name) ? draft.skip.filter((n) => n !== name) : [...draft.skip, name] });
  return (
    <>
      <Field label="Compose file or docker run" htmlFor="k-add-compose" hint="⌘/Ctrl + Enter adds it">
        <Textarea
          id="k-add-compose"
          {...first}
          mono
          spellCheck={false}
          rows={6}
          value={draft.text}
          placeholder={"services:\n  web:\n    image: nginx:1.27\n\nor: docker run -d -e KEY=value redis:7"}
          onChange={(e) => set({ text: e.target.value })}
          className="max-h-48 min-h-28"
        />
      </Field>
      {services.length > 1 && (
        <fieldset className="mb-3 flex flex-col gap-0.5" aria-label="Services to import">
          {services.map((s) => {
            const on = !draft.skip.includes(s.name);
            return (
              <label key={s.name} className="flex h-8 cursor-default items-center gap-2.5 rounded-sm px-2 text-[13px] hover:bg-surface-2">
                <input type="checkbox" className="peer sr-only" checked={on} onChange={() => toggle(s.name)} />
                <span
                  className={cn(
                    "grid size-4 place-items-center rounded-[5px] shadow-[0_0_0_1px_var(--color-line-strong)] transition-[background-color,scale] duration-150 ease-out peer-focus-visible:ring-2 peer-focus-visible:ring-accent/70 peer-active:scale-90",
                    on && "bg-accent shadow-none",
                  )}
                >
                  <Check size={11} strokeWidth={3} className={cn("text-white transition-[opacity,scale] duration-150", on ? "scale-100 opacity-100" : "scale-50 opacity-0")} />
                </span>
                <span className={cn("truncate", on ? "text-fg" : "text-fg-subtle line-through")}>{s.name}</span>
                <span className="ml-auto truncate font-mono text-2xs text-fg-subtle">{s.image ?? `build: ${s.build ?? "."}`}</span>
                {s.dependsOn.length > 0 && <span className="text-2xs text-fg-subtle">→ {s.dependsOn.join(", ")}</span>}
              </label>
            );
          })}
        </fieldset>
      )}
    </>
  );
}

function TemplateForm({ draft, set }: FormProps) {
  const spring = useSpring("bouncy");
  const cur = templates.find((t) => t.id === draft.template) ?? templates[0]!;
  return (
    <fieldset className="mb-3 grid grid-cols-2 gap-1.5" aria-label="Template">
      {templates.map((t) => {
        const on = t === cur;
        const n = parseCompose(t.compose).services.length;
        return (
          <label
            key={t.id}
            className={cn(
              "relative flex cursor-default items-center gap-2.5 rounded-md p-2.5 select-none has-focus-visible:ring-2 has-focus-visible:ring-accent/70 transition-[scale] duration-150 ease-out active:scale-[0.98]",
              !on && "hover:bg-surface-2",
            )}
          >
            <input type="radio" name="k-add-template" className="sr-only" checked={on} data-back={on ? "" : undefined} onChange={() => set({ template: t.id })} />
            {on && <motion.span layoutId="k-add-template" transition={spring} className="absolute inset-0 rounded-md bg-surface-3 shadow-[0_0_0_1px_var(--color-line-strong)]" />}
            <span className="relative">
              <NodeIcon icon={t.icon} name={t.label} size={28} />
            </span>
            <span className="relative min-w-0 flex-1">
              <span className="block truncate text-[13px] text-fg">{t.label}</span>
              <span className="block truncate text-2xs text-fg-subtle">{t.hint}</span>
            </span>
            <span className="relative text-2xs text-fg-subtle tabular">{n > 1 ? `${n} services` : ""}</span>
          </label>
        );
      })}
    </fieldset>
  );
}

/** "What Kild will add": the inferred name and icon of each item, then the plan lines. */
function PlanCard({ plan, editableName, draft, set, hideItems }: { plan: Plan; editableName: boolean; draft: Draft; set(p: Partial<Draft>): void; hideItems: boolean }) {
  const spring = useSpring("snappy");
  const body: ReactNode = plan.error ? (
    <div className="flex items-center gap-2 py-1 text-xs text-fg-subtle">
      <AlertCircle size={14} aria-hidden />
      {plan.error}
    </div>
  ) : (
    <>
      {!hideItems &&
        plan.items.map((it) => (
          <div key={it.name} className="flex h-8 items-center gap-2.5">
            <NodeIcon icon={it.icon} name={it.name} size={22} />
            {editableName ? (
              <Input
                aria-label="Name"
                value={draft.name}
                placeholder={it.name}
                onChange={(e) => set({ name: e.target.value })}
                className="h-7 max-w-56 bg-transparent font-display text-[14px] shadow-none placeholder:text-fg hover:not-disabled:shadow-[0_0_0_1px_var(--color-line)]"
              />
            ) : (
              <span className="truncate font-display text-[14px] text-fg">{it.name}</span>
            )}
            {it.kind === "database" && <Database size={12} className="shrink-0 text-fg-subtle" aria-label="Database" />}
            <span className="ml-auto truncate font-mono text-2xs text-fg-subtle">{it.source?.image ?? (it.source?.repo ? it.source.repo.replace(/^https?:\/\//, "") : draft.folder ? `upload: ${draft.folder.name}/` : "no source")}</span>
            {it.dependsOn?.length ? <span className="shrink-0 text-2xs text-fg-subtle">→ {it.dependsOn.join(", ")}</span> : null}
          </div>
        ))}
      {plan.lines.map((l) => (
        <div key={l} className="flex items-start gap-2 py-0.5 text-xs text-fg-muted">
          <Info size={12} className="mt-0.5 shrink-0 text-fg-subtle" aria-hidden />
          <span className="text-pretty">{l}</span>
        </div>
      ))}
    </>
  );
  return (
    <section aria-label="What will be added" aria-live="polite" className="rounded-md bg-canvas/60 px-3 py-2 shadow-[0_0_0_1px_var(--color-line)]">
      <div className="mb-1 text-2xs font-medium tracking-wide text-fg-subtle uppercase">Will be staged</div>
      <AnimatePresence initial={false} mode="popLayout">
        <motion.div key={plan.error ? "err" : "ok"} initial={{ opacity: 0, y: 4 }} animate={{ opacity: 1, y: 0 }} exit={{ opacity: 0, transition: { duration: 0.08 } }} transition={spring}>
          {body}
        </motion.div>
      </AnimatePresence>
    </section>
  );
}
