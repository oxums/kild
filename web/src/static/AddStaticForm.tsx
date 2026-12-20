// The Add picker's "Static site" form: from a repository (Kild reads it and
// proposes the build: framework chip, build command, output folder, install
// command, notes, all editable before adding, like Vercel's and Netlify's
// import screens) or from a folder you drop (it uploads right after the deploy
// that creates the site, like Netlify Drop).
import { useQuery } from "@tanstack/react-query";
import { AnimatePresence, motion } from "motion/react";
import { AlertCircle, FolderOpen, FolderUp, GitBranch, Sparkles, TriangleAlert } from "lucide-react";
import { useEffect, useState, type DragEvent } from "react";
import type { FormProps } from "@/canvas/add/StepForm";
import { detect } from "@/canvas/detect";
import { cn } from "@/lib/cn";
import { bytes } from "@/lib/format";
import { useSpring } from "@/lib/motion";
import { fromEntry } from "@/lib/pack";
import { errorText } from "@/panel/ops";
import { alwaysIgnored, pickFolder, type Folder } from "@/panel/upload";
import { getSetting, useSetting } from "@/settings/store";
import { useRepoPicker } from "@/sources/RepoPicker";
import { repoRef } from "@/sources/logic";
import { Field, Input } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import { SpinnerClassic, SpinnerScan } from "@/ui/spinners";
import { staticApi, staticKey, type DetectInput } from "./api";
import { filesLabel, suggestRoot } from "./logic";
import { buildOf, dirError, staticDraftOf, type StaticDraft } from "./plan";
import { siteFiles } from "./upload";

/** First field of the form: Backspace on it while empty goes back (the picker's convention). */
const first = { "data-back": "" } as const;

export function AddStaticForm(p: FormProps) {
  const s = staticDraftOf(p.draft);
  const setStatic = (patch: Partial<StaticDraft>) => p.set({ static: { ...s, ...patch } });
  return (
    <>
      <div className="mb-3 flex items-center gap-2">
        <Segmented
          size="sm"
          aria-label="Where the files come from"
          value={s.mode}
          onChange={(mode) => setStatic({ mode })}
          items={[
            { value: "repo", label: "Repository", icon: GitBranch },
            { value: "folder", label: "Folder", icon: FolderUp },
          ]}
        />
        <span className="truncate text-2xs text-fg-subtle">{s.mode === "repo" ? "Builds on every push" : "Upload the files your build wrote"}</span>
      </div>
      {s.mode === "repo" ? <RepoPart {...p} s={s} setStatic={setStatic} /> : <FolderPart {...p} />}
    </>
  );
}

function RepoPart({ draft, set, view, s, setStatic }: FormProps & { s: StaticDraft; setStatic(p: Partial<StaticDraft>): void }) {
  const branchDefault = useSetting("ui.add.default_branch");
  const projectId = view?.environment.projectId ?? "";
  const picker = useRepoPicker({ enabled: true, value: draft.repo, projectId, onPick: (r) => set({ repo: repoRef(r), repoBranch: r.defaultBranch }) });
  const root = draft.rootDir.trim().replace(/\\/g, "/").replace(/^\.?\/+|\/+$/g, "");
  const rootErr = dirError("The root directory", root);
  const b = buildOf(s);
  const outErr = dirError("The output directory", b.outputDirectory);
  return (
    <>
      <Field label="Repository" htmlFor="k-add-repo" hint="Type to search your GitHub repositories, or paste a URL or owner/name">
        <Input
          id="k-add-repo"
          {...first}
          {...picker.inputProps}
          mono
          spellCheck={false}
          autoComplete="off"
          value={draft.repo}
          placeholder="github.com/acme/site"
          onChange={(e) => set({ repo: e.target.value, repoBranch: "" })}
        />
      </Field>
      {picker.element}
      <div className="grid grid-cols-2 gap-3">
        <Field label="Branch" htmlFor="k-add-branch" hint="Pushes to it deploy the site">
          <Input id="k-add-branch" mono spellCheck={false} value={draft.branch} placeholder={draft.repoBranch || branchDefault || "Default branch"} onChange={(e) => set({ branch: e.target.value })} />
        </Field>
        <Field label="Root directory" htmlFor="k-add-root" error={rootErr} hint={rootErr ? undefined : "For monorepos: where the build runs"}>
          <Input id="k-add-root" mono spellCheck={false} autoComplete="off" value={draft.rootDir} placeholder="/" aria-invalid={!!rootErr} onChange={(e) => set({ rootDir: e.target.value })} />
        </Field>
      </div>
      <Detection projectId={projectId} repo={draft.repo} branch={draft.branch || draft.repoBranch} rootDir={rootErr ? "" : root} s={s} setStatic={setStatic} />
      <div className="grid grid-cols-[1fr_9rem] gap-3">
        <Field label="Build command" htmlFor="k-add-build" hint={b.buildCommand ? "Runs after installing dependencies" : "Empty: no build, the output folder is served as it is"}>
          <Input id="k-add-build" mono spellCheck={false} autoComplete="off" value={s.buildCommand ?? s.detected?.buildCommand ?? ""} placeholder="npm run build" onChange={(e) => setStatic({ buildCommand: e.target.value })} />
        </Field>
        <Field label="Output directory" htmlFor="k-add-out" error={outErr} hint={outErr ? undefined : ". for the root"}>
          <Input id="k-add-out" mono spellCheck={false} autoComplete="off" value={s.outputDirectory ?? s.detected?.outputDirectory ?? ""} placeholder="dist" aria-invalid={!!outErr} onChange={(e) => setStatic({ outputDirectory: e.target.value })} />
        </Field>
      </div>
      <Field label="Install command" htmlFor="k-add-install" hint="Empty: npm, pnpm, yarn or bun, picked from the lock file">
        <Input id="k-add-install" mono spellCheck={false} autoComplete="off" value={s.installCommand ?? s.detected?.installCommand ?? ""} placeholder="pnpm install --frozen-lockfile" onChange={(e) => setStatic({ installCommand: e.target.value })} />
      </Field>
    </>
  );
}

/** What Kild read in the repository: the framework as a chip, and notes worth checking before the first deploy. */
function Detection({ projectId, repo, branch, rootDir, s, setStatic }: { projectId: string; repo: string; branch: string; rootDir: string; s: StaticDraft; setStatic(p: Partial<StaticDraft>): void }) {
  const spring = useSpring("snappy");
  const d = detect(/^[\w.-]+\/[\w.-]+$/.test(repo.trim()) ? `github.com/${repo.trim()}` : repo);
  const target = d.kind === "repo" ? d.repo : "";
  // Ask once typing settles (ui.add.plan_delay), not on every key.
  const [settled, setSettled] = useState(target);
  useEffect(() => {
    const t = setTimeout(() => setSettled(target), getSetting("ui.add.plan_delay"));
    return () => clearTimeout(t);
  }, [target]);
  const input: DetectInput = { projectId, repo: settled, branch: branch || undefined, rootDirectory: rootDir || undefined };
  const q = useQuery({ queryKey: staticKey.detect(input), queryFn: () => staticApi.detect(input), enabled: !!settled && !!projectId && settled === target, staleTime: 60_000, retry: false });
  // A new detection fills the fields the user hasn't typed in (they keep their own values).
  useEffect(() => {
    if (q.data) setStatic({ detected: q.data });
    // oxlint-disable-next-line react-hooks/exhaustive-deps, react/exhaustive-effect-dependencies -- only when a new answer arrives
  }, [q.data]);
  const det = q.data ?? s.detected;
  return (
    <AnimatePresence initial={false}>
      {target && (
        <motion.div key="detect" initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="overflow-hidden">
          <section aria-live="polite" className="mt-0.5 mb-3 rounded-md bg-tint/[0.025] px-3 py-2 shadow-[0_0_0_1px_var(--color-line)]">
            {q.error ? (
              <p className="flex gap-1.5 text-xs text-danger">
                <AlertCircle size={13} className="mt-0.5 shrink-0" aria-hidden />
                <span>{errorText(q.error)}</span>
              </p>
            ) : q.isFetching && !det ? (
              <p className="flex h-5 items-center gap-2 text-xs text-fg-subtle">
                <SpinnerClassic size={13} />
                Reading {target.replace(/^https?:\/\//, "")} to see how it builds…
              </p>
            ) : det ? (
              <div className={cn("flex flex-col gap-1.5 transition-opacity duration-200", q.isFetching && "opacity-60")}>
                <div className="flex h-5 items-center gap-2 text-xs">
                  <Sparkles size={13} className="shrink-0 text-accent" aria-hidden />
                  {det.framework ? (
                    <>
                      <span className="text-fg-muted">Detected</span>
                      <motion.span key={det.framework} initial={{ scale: 0.9, opacity: 0 }} animate={{ scale: 1, opacity: 1 }} transition={spring} className="inline-flex h-5 items-center rounded-full bg-accent/14 px-2 font-mono text-2xs text-accent">
                        {det.framework}
                      </motion.span>
                      <span className="truncate text-fg-subtle">the build below is filled in from it</span>
                    </>
                  ) : (
                    <span className="text-fg-muted">No framework found: fill in the build, or leave it empty to serve files as they are</span>
                  )}
                </div>
                {(det.notes ?? []).map((n) => (
                  <p key={n} className="flex gap-1.5 text-2xs text-pretty text-warning">
                    <TriangleAlert size={12} className="mt-px shrink-0" aria-hidden />
                    <span>{n}</span>
                  </p>
                ))}
              </div>
            ) : (
              <p className="h-5 text-xs text-fg-subtle">Kild reads the repository to propose the build once you stop typing.</p>
            )}
          </section>
        </motion.div>
      )}
    </AnimatePresence>
  );
}

function FolderPart({ draft, set }: FormProps) {
  const [busy, setBusy] = useState(false);
  const [over, setOver] = useState(false);
  const spring = useSpring("bouncy");
  const take = (f: Folder | null | undefined) => {
    if (!f) return;
    // Always-ignored folders (node_modules, .git) never go up; .gitignore does not apply to a build's output.
    set({ folder: { name: f.name, files: siteFiles(f.files, alwaysIgnored()).map((x) => ({ path: x.path, file: x.file })) } });
  };
  const onDrop = async (e: DragEvent) => {
    e.preventDefault();
    setOver(false);
    const entry = [...e.dataTransfer.items].find((i) => i.kind === "file")?.webkitGetAsEntry();
    if (!entry?.isDirectory) return;
    setBusy(true);
    try {
      take(await fromEntry(entry as FileSystemDirectoryEntry, alwaysIgnored()));
    } finally {
      setBusy(false);
    }
  };
  const f = draft.folder;
  const size = f ? f.files.reduce((n, x) => n + x.file.size, 0) : 0;
  const sub = f ? suggestRoot(f.files.map((x) => x.path)) : null;
  return (
    <Field label="Folder" hint="The folder your build writes, with index.html at its top. Only files the server lacks are sent.">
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
          over ? "border-accent bg-accent/[0.06]" : "border-line-strong hover:bg-tint/[0.03]",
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
              <span className="block truncate font-medium text-fg">
                {f.name}
                {sub ? <span className="text-fg-subtle">/{sub}</span> : null}
              </span>
              <span className="block truncate text-2xs text-fg-subtle">
                {filesLabel(f.files.length)}, {bytes(size, 1)} · click to pick another
              </span>
            </span>
          </>
        ) : (
          <>
            <FolderUp size={18} className="shrink-0 text-fg-subtle" aria-hidden />
            <span className="text-fg-muted">Choose a folder, or drop one here (dist, build, out…)</span>
          </>
        )}
      </motion.button>
    </Field>
  );
}
