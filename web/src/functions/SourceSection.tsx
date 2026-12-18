// A function's Source (Settings tab, D121): Manual (the Code tab's files),
// Git file (a file or folder of a repository) or Build output (a file or
// folder of the repository's build). The same segmented switch as a
// service's Source (panel/source-kind.ts), each option's fields under it.
// Saving is a revision of its own and deploys it (PUT /v1/functions/{id}),
// like the Code tab's Deploy; the deployment fetches the code, and pushes to
// the branch redeploy it.
//
// Patterns: Cloudflare Workers Builds (connect a repository, a root directory
// for monorepos, build watch paths so unrelated pushes don't redeploy),
// Netlify/Vercel ("the function is a file of the build's output"), and the
// service Source switch for the look. Repository field = the GitHub repo
// picker's combobox (sources/RepoPicker.tsx).
import { ExternalLink, FileCode2, GitBranch, Hammer, Copy, RotateCw, Upload, Undo2 } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState } from "react";
import { api } from "@/api/api";
import { ApiError } from "@/api/api";
import type { Resource } from "@/api/types";
import { Reveal } from "@/forms/widgets/common";
import { ago } from "@/lib/format";
import { useReduce, useSpring } from "@/lib/motion";
import { copy, errorText } from "@/panel/ops";
import { getPanel, openDeployment } from "@/panel/panel-store";
import { useRepoPicker } from "@/sources/RepoPicker";
import { repoRef } from "@/sources/logic";
import { Button } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { Field, Input } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import { Select } from "@/ui/select";
import { Skeleton } from "@/ui/skeleton";
import { SpinnerClassic } from "@/ui/spinners";
import { Switch } from "@/ui/switch";
import { toast } from "@/ui/toast";
import { functionsApi, type FnSource, type FunctionView } from "./api";
import { BUSY_STATES, originLabel, sourceErrors, sourceKind, switchSource, type SourceKind } from "./logic";
import { putFunction, useFunction, useRunners } from "./queries";

const HINTS: Record<SourceKind, string> = {
  manual: "The code is what you edit in the Code tab.",
  git: "A file or folder of a repository, fetched at every deploy. Pushes that change it redeploy.",
  build: "Kild builds the repository and runs a file or folder of the result, e.g. dist/worker.js.",
};

const BUILDERS = [
  { value: "auto", label: "Auto-detect", description: "The Dockerfile if there is one, else buildpacks" },
  { value: "dockerfile", label: "Dockerfile", description: "Builds your Dockerfile with BuildKit" },
  { value: "buildpacks", label: "Buildpacks", description: "Detects the language and runs its build" },
  { value: "nixpacks", label: "Nixpacks", description: "For projects with a nixpacks.toml (b/nixpacks)" },
] as const;

type Builder = (typeof BUILDERS)[number]["value"];

export function FunctionSourceSection({ resource }: { resource: Resource }) {
  const { data: fn } = useFunction(resource.id);
  if (!fn) return <Skeleton className="h-28 rounded-[12px]" />;
  return <Editor key={fn.id} fn={fn} />;
}

function Editor({ fn }: { fn: FunctionView }) {
  const saved: FnSource = fn.spec.source ?? { kind: "manual" };
  const [draft, setDraft] = useState<FnSource>(saved);
  const [base, setBase] = useState(saved);
  const [tried, setTried] = useState(false);
  const [browsing, setBrowsing] = useState(false);
  const runners = useRunners().data;
  const tier = runners?.find((r) => r.id === fn.runner)?.tier ?? fn.spec.tier;
  const kind = sourceKind(draft);
  const key = (s: FnSource) => JSON.stringify({ ...s, kind: sourceKind(s) });
  const dirty = key(draft) !== key(saved);

  // A save elsewhere (the Code tab, another person): take it unless we have edits.
  // Compared by value: with no source set, `saved` is a fresh object every render.
  if (key(saved) !== key(base)) {
    setBase(saved);
    if (key(draft) === key(base)) setDraft(saved);
  }

  const set = (p: Partial<FnSource>) => setDraft((d) => ({ ...d, ...p }));
  const errs = sourceErrors(draft);
  const shown = (k: keyof typeof errs) => (tried ? errs[k] : undefined);
  const picker = useRepoPicker({
    enabled: kind !== "manual" && browsing,
    value: draft.repo ?? "",
    projectId: fn.projectId,
    onPick: (r) => {
      set({ repo: repoRef(r), branch: "" });
      setBrowsing(false);
    },
  });
  const processOnly = tier === "process";
  const fetchDisabled = processOnly ? "This runner builds a container from the function's own files: pick an isolate runner (f/deno, f/workerd) in the Code tab first." : undefined;

  const save = async () => {
    setTried(true);
    if (Object.keys(errs).length) return;
    try {
      const res = await functionsApi.save(fn.id, { spec: { ...fn.spec, source: draft, origin: undefined }, baseRevision: fn.revision, deploy: true });
      putFunction(res.function);
      setTried(false);
      const d = res.deployment;
      toast({
        title: kind === "manual" ? "Saved: deploying the Code tab's files" : "Saved: fetching the code",
        description: kind === "manual" ? undefined : "The deployment builds the fetch, then runs what it got.",
        tone: "success",
        ...(d ? { action: { label: "Open", onClick: () => openDeployment(fn.id, d.id, "build") } } : {}),
      });
    } catch (e) {
      const overwrite = e instanceof ApiError && e.code === "function_changed";
      toast({ title: "Couldn't save the source", description: errorText(e), tone: "danger", ...(overwrite ? { duration: Infinity } : {}) });
    }
  };

  return (
    <div className="mb-3 flex flex-col gap-2">
      <Segmented
        aria-label="Code comes from"
        className="w-full [&>*]:flex-1"
        value={kind}
        onChange={(k) => setDraft((d) => switchSource(d, k))}
        items={[
          { value: "manual", label: "Manual", icon: FileCode2 },
          { value: "git", label: "Git file", icon: GitBranch, disabled: kind === "git" ? undefined : fetchDisabled },
          { value: "build", label: "Build output", icon: Hammer, disabled: kind === "build" ? undefined : fetchDisabled },
        ]}
      />
      <p className="min-h-8 text-xs text-fg-subtle">{HINTS[kind]}</p>

      <Reveal show={kind === "manual"}>
        <Button size="sm" variant="secondary" icon={FileCode2} className="mb-1" onClick={() => getPanel()?.setTab("code")}>
          Open the Code tab
        </Button>
      </Reveal>

      <Reveal show={kind !== "manual"}>
        <div className="flex flex-col gap-1">
          <Field label="Repository" htmlFor="k-fn-repo" error={shown("repo")} hint="Type to search your GitHub repositories, or paste owner/name or a clone URL">
            <Input
              id="k-fn-repo"
              {...picker.inputProps}
              mono
              spellCheck={false}
              autoComplete="off"
              placeholder="github.com/acme/edge"
              value={draft.repo ?? ""}
              aria-invalid={!!shown("repo")}
              onFocus={() => setBrowsing(true)}
              onChange={(e) => {
                setBrowsing(true);
                set({ repo: e.target.value });
              }}
            />
          </Field>
          {picker.element}
          <div className="grid grid-cols-2 gap-3">
            <Field label="Branch" htmlFor="k-fn-branch" hint="Empty: the default branch">
              <Input id="k-fn-branch" mono spellCheck={false} autoComplete="off" placeholder="Default branch" value={draft.branch ?? ""} onChange={(e) => set({ branch: e.target.value })} />
            </Field>
            <Field
              label={kind === "git" ? "Path" : "Output path"}
              htmlFor="k-fn-path"
              error={shown("path")}
              hint={kind === "git" ? "A file or a folder; empty: the whole repository" : "In the built image, relative to its working directory"}
            >
              <Input
                id="k-fn-path"
                mono
                spellCheck={false}
                autoComplete="off"
                placeholder={kind === "git" ? "workers/hello.ts" : "dist/worker.js"}
                value={draft.path ?? ""}
                aria-invalid={!!shown("path")}
                onChange={(e) => set({ path: e.target.value })}
              />
            </Field>
          </div>
          <Reveal show={kind === "build"}>
            <div className="grid grid-cols-2 gap-3">
              <Field label="Builder" hint="As a service's Build setting">
                <Select<Builder> aria-label="Builder" value={(draft.builder || "auto") as Builder} onChange={(b) => set({ builder: b })} items={BUILDERS.map((b) => ({ ...b }))} />
              </Field>
              <Field label="Root directory" htmlFor="k-fn-root" error={shown("rootDirectory")} hint="Where the build runs (monorepos)">
                <Input id="k-fn-root" mono spellCheck={false} autoComplete="off" placeholder="/" value={draft.rootDirectory ?? ""} onChange={(e) => set({ rootDirectory: e.target.value })} />
              </Field>
            </div>
          </Reveal>
          <Field label="Entry file" htmlFor="k-fn-entry" error={shown("entry")} hint="Among the fetched files. Empty: the only file, or index.ts, worker.js…">
            <Input id="k-fn-entry" mono spellCheck={false} autoComplete="off" placeholder="Automatic" value={draft.entry ?? ""} onChange={(e) => set({ entry: e.target.value })} />
          </Field>
          <label htmlFor="k-fn-autodeploy" className="flex h-8 cursor-pointer items-center justify-between gap-3 text-xs text-fg-muted">
            <span>Redeploy when a push changes it</span>
            <Switch id="k-fn-autodeploy" checked={draft.autoDeploy !== false} onCheckedChange={(v) => set({ autoDeploy: v })} />
          </label>
        </div>
      </Reveal>

      {sourceKind(saved) !== "manual" && <Fetched fn={fn} />}

      <AnimatePresence initial={false}>{dirty && <SaveRow onRevert={() => (setDraft(saved), setTried(false))} onSave={save} />}</AnimatePresence>
    </div>
  );
}

function SaveRow({ onRevert, onSave }: { onRevert(): void; onSave(): Promise<void> }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  return (
    <motion.div
      initial={{ opacity: 0, y: reduce ? 0 : 8, scale: 0.98 }}
      animate={{ opacity: 1, y: 0, scale: 1 }}
      exit={{ opacity: 0, y: reduce ? 0 : 6, transition: { duration: 0.12 } }}
      transition={spring}
      className="flex items-center justify-end gap-2"
    >
      <Button size="sm" variant="ghost" icon={Undo2} onClick={onRevert}>
        Revert
      </Button>
      <Button size="sm" variant="primary" icon={Upload} onClick={onSave}>
        Save and deploy
      </Button>
    </motion.div>
  );
}

/** What the serving deployment fetched, with Fetch again; right-click for the rest. */
function Fetched({ fn }: { fn: FunctionView }) {
  const code = fn.code;
  const busy = !!fn.latest && BUSY_STATES.has(fn.latest.state);
  const failed = fn.latest?.state === "failed";
  const again = () => api.redeploy(fn.id).then(() => undefined, (e) => toast({ title: "Couldn't fetch again", description: errorText(e), tone: "danger" }));
  const onContextMenu = useContextMenu(() => [
    { kind: "item", label: "Fetch again and deploy", icon: RotateCw, onSelect: () => void again() },
    ...(code
      ? [
          { kind: "item" as const, label: "Open the deployment", icon: ExternalLink, onSelect: () => openDeployment(fn.id, code.deploymentId, "build") },
          { kind: "item" as const, label: "Copy where it came from", icon: Copy, onSelect: () => void copy(originLabel(code.origin), "source") },
        ]
      : []),
    { kind: "item", label: "View the code", icon: FileCode2, onSelect: () => getPanel()?.setTab("code") },
  ]);
  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the context menu repeats the buttons' actions
    <div onContextMenu={onContextMenu} className="flex min-h-11 items-center gap-2 rounded-md bg-surface-2 px-3 py-1.5 text-xs shadow-[0_0_0_1px_var(--color-line)]">
      <span className="grid size-4 shrink-0 place-items-center text-fg-subtle">{busy ? <SpinnerClassic size={13} /> : <GitBranch size={13} aria-hidden />}</span>
      <span className="min-w-0 flex-1">
        <span className="block truncate font-mono text-[11px] text-fg">{code ? originLabel(code.origin) : busy ? "Fetching the code…" : "Not fetched yet"}</span>
        <span className={failed ? "block truncate text-danger" : "block truncate text-fg-subtle"} title={failed ? fn.latest?.message : undefined}>
          {busy
            ? "A deployment is fetching it now"
            : failed
              ? `The last fetch failed: ${fn.latest?.message ?? "see its build log"}`
              : code
                ? `Running ${code.files?.length ?? 0} ${code.files?.length === 1 ? "file" : "files"} · fetched ${ago(code.origin.fetchedAt)}`
                : "Deploy to fetch it"}
        </span>
      </span>
      <Button size="sm" variant="ghost" icon={RotateCw} disabled={busy} onClick={again}>
        Fetch again
      </Button>
    </div>
  );
}
