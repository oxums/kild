// A function's Source (Settings tab, D121): Manual (the Code tab's files, or
// the uploaded component), Git file (a file or folder of a repository), Build
// output (a file or folder of the repository's build) or, where the runner
// takes components (f/wasm), Registry (a component's reference). The same
// segmented switch as a service's Source (panel/source-kind.ts), each option's
// fields under it.
// Saving is a revision of its own and deploys it (PUT /v1/functions/{id}),
// like the Code tab's Deploy; the deployment fetches the code, and pushes to
// the branch redeploy it.
//
// Patterns: Cloudflare Workers Builds (connect a repository, a root directory
// for monorepos, build watch paths so unrelated pushes don't redeploy),
// Netlify/Vercel ("the function is a file of the build's output"), and the
// service Source switch for the look. Repository field = the GitHub repo
// picker's combobox (sources/RepoPicker.tsx). Registry: one reference field that
// says whether it can move (a tag) or not (a digest), as wasmCloud's tools warn
// about tags that move (https://docs.rs/wash-lib/0.33.0/src/wash_lib/registry.rs.html)
// and the CNCF layout names components by digest
// (https://tag-runtime.cncf.io/wgs/wasm/deliverables/wasm-oci-artifact/).
import { ExternalLink, FileCode2, GitBranch, Hammer, Copy, Package, RotateCw, Upload, Undo2 } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState } from "react";
import { api } from "@/api/api";
import { ApiError } from "@/api/api";
import type { Resource } from "@/api/types";
import { Reveal } from "@/forms/widgets/common";
import { ago, bytes } from "@/lib/format";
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
import { BUSY_STATES, cleanSource, compiles, forRunner, originLabel, originText, sourceErrors, sourceKind, switchSource, takesComponent, type SourceKind } from "./logic";
import { putFunction, useFunction, useRunners } from "./queries";

const HINTS: Record<SourceKind, string> = {
  manual: "The code is what you edit in the Code tab.",
  git: "A file or folder of a repository, fetched at every deploy. Pushes that change it redeploy.",
  build: "Kild builds the repository and runs a file or folder of the result, e.g. dist/worker.js.",
  oci: "A component in a registry, pulled at every deploy. A tag is read again each time, and each deployment keeps the digest it got; add @sha256:… to pin it.",
};
/** The same on a runner that takes one compiled component. */
const COMPONENT_HINTS: Record<SourceKind, string> = {
  manual: "The code is the .wasm component you upload in the Code tab.",
  git: "A .wasm component in a repository, or a function in Rust, Go, JavaScript, TypeScript or Python that Kild compiles at every deploy. Pushes that change it redeploy.",
  build: "Kild builds the repository and runs the .wasm component of the result, e.g. /out/app.wasm of a Dockerfile.",
  oci: HINTS.oci,
};
const PINNED = "Pinned by its digest: every deploy runs exactly this component. Write a tag instead to follow new ones.";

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
  const runner = runners?.find((r) => r.id === fn.runner);
  const tier = runner?.tier || fn.spec.tier;
  const kind = sourceKind(draft);
  const wasm = takesComponent(runner, fn.spec, fn.code);
  // Files that Kild compiles (D363) are the Code tab's, like any other files; what is fetched is still a component.
  const component = wasm && !(kind === "manual" && compiles(runner, fn.spec));
  const key = (s: FnSource) => JSON.stringify(cleanSource(s));
  const dirty = key(draft) !== key(saved);

  // A save elsewhere (the Code tab, another person): take it unless we have edits.
  // Compared by value: with no source set, `saved` is a fresh object every render.
  if (key(saved) !== key(base)) {
    setBase(saved);
    if (key(draft) === key(base)) setDraft(saved);
  }

  const set = (p: Partial<FnSource>) => setDraft((d) => ({ ...d, ...p }));
  const repoKind = kind === "git" || kind === "build";
  const errs = sourceErrors(draft);
  const shown = (k: keyof typeof errs) => (tried ? errs[k] : undefined);
  const picker = useRepoPicker({
    enabled: repoKind && browsing,
    value: draft.repo ?? "",
    projectId: fn.projectId,
    onPick: (r) => {
      set({ repo: repoRef(r), branch: "" });
      setBrowsing(false);
    },
  });
  const processOnly = tier === "process";
  const fetchDisabled = processOnly ? "This runner builds a container from the function's own files: pick an isolate runner (f/deno or f/workerd, or f/wasm for WebAssembly) in the Code tab first." : undefined;
  // Four options fit the narrowest panel only small, with short names and no icons.
  const four = wasm || kind === "oci" || sourceKind(saved) === "oci";
  // Back on Manual a component's function keeps what it fetched last.
  const keeps = fn.spec.artifact ?? fn.code?.artifact;
  const noCode = kind === "manual" && component && !keeps ? "No deployment has fetched a component to keep. Upload one instead: Code tab, Upload instead." : undefined;

  const save = async () => {
    setTried(true);
    if (Object.keys(errs).length) return;
    try {
      const spec = { ...fn.spec, source: cleanSource(draft), origin: undefined, ...(component && kind === "manual" ? { files: undefined, entry: undefined, artifact: keeps } : {}) };
      const res = await functionsApi.save(fn.id, { spec: forRunner(spec, component), baseRevision: fn.revision, deploy: true });
      putFunction(res.function);
      setTried(false);
      const d = res.deployment;
      toast({
        title: kind !== "manual" ? "Saved: fetching the code" : component ? "Saved: deploying the component it has" : "Saved: deploying the Code tab's files",
        description: repoKind ? "The deployment builds the fetch, then runs what it got." : kind === "oci" ? "The deployment pulls the component, then runs it." : undefined,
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
        size={four ? "sm" : "md"}
        value={kind}
        onChange={(k) => setDraft((d) => switchSource(d, k))}
        items={
          four
            ? [
                { value: "manual", label: "Manual" },
                { value: "git", label: "Git", title: "A .wasm file or source files of a repository", disabled: kind === "git" ? undefined : fetchDisabled },
                { value: "build", label: "Build", title: "The .wasm file a build of the repository writes", disabled: kind === "build" ? undefined : fetchDisabled },
                { value: "oci", label: "Registry", title: "A component by its OCI reference", disabled: kind === "oci" || wasm ? undefined : "This runner runs source files: pick f/wasm in the Code tab first." },
              ]
            : [
                { value: "manual", label: "Manual", icon: FileCode2 },
                { value: "git", label: "Git file", icon: GitBranch, disabled: kind === "git" ? undefined : fetchDisabled },
                { value: "build", label: "Build output", icon: Hammer, disabled: kind === "build" ? undefined : fetchDisabled },
              ]
        }
      />
      <p className={four ? "min-h-12 text-xs text-fg-subtle" : "min-h-8 text-xs text-fg-subtle"}>
        {noCode ?? (kind === "oci" && draft.ref?.includes("@sha256:") ? PINNED : (component ? COMPONENT_HINTS : HINTS)[kind])}
      </p>

      <Reveal show={kind === "manual"}>
        <Button size="sm" variant="secondary" icon={component ? Package : FileCode2} className="mb-1" onClick={() => getPanel()?.setTab("code")}>
          {component ? "Upload in the Code tab" : "Open the Code tab"}
        </Button>
      </Reveal>

      <Reveal show={kind === "oci"}>
        <Field label="Reference" htmlFor="k-fn-ref" error={shown("ref")} hint="The registry, the name, and a tag or a digest: ghcr.io/owner/name:1.0. A private one needs a login in registry.mirror.logins.">
          <Input id="k-fn-ref" mono spellCheck={false} autoComplete="off" placeholder="ghcr.io/acme/hello:1.0" value={draft.ref ?? ""} aria-invalid={!!shown("ref")} onChange={(e) => set({ ref: e.target.value })} />
        </Field>
      </Reveal>

      <Reveal show={repoKind}>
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
              hint={
                kind === "build"
                  ? `${component ? "The .wasm file, or its folder, in" : "In"} the built image, relative to its working directory`
                  : component
                    ? "The .wasm file, or the folder with it or with the source; empty: the whole repository"
                    : "A file or a folder; empty: the whole repository"
              }
            >
              <Input
                id="k-fn-path"
                mono
                spellCheck={false}
                autoComplete="off"
                placeholder={component ? (kind === "git" ? "functions/hello" : "/out/app.wasm") : kind === "git" ? "workers/hello.ts" : "dist/worker.js"}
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
          <Field label="Entry file" htmlFor="k-fn-entry" error={shown("entry")} hint={component ? (kind === "git" ? "Which .wasm or source file, when the folder has several. Empty: found by itself" : "Which .wasm file, when the folder has several. Empty: the only one") : "Among the fetched files. Empty: the only file, or index.ts, worker.js…"}>
            <Input id="k-fn-entry" mono spellCheck={false} autoComplete="off" placeholder="Automatic" value={draft.entry ?? ""} onChange={(e) => set({ entry: e.target.value })} />
          </Field>
          <label htmlFor="k-fn-autodeploy" className="flex h-8 cursor-pointer items-center justify-between gap-3 text-xs text-fg-muted">
            <span>Redeploy when a push changes it</span>
            <Switch id="k-fn-autodeploy" checked={draft.autoDeploy !== false} onCheckedChange={(v) => set({ autoDeploy: v })} />
          </label>
        </div>
      </Reveal>

      {sourceKind(saved) !== "manual" && <Fetched fn={fn} />}

      <AnimatePresence initial={false}>{dirty && <SaveRow disabled={!!noCode} onRevert={() => (setDraft(saved), setTried(false))} onSave={save} />}</AnimatePresence>
    </div>
  );
}

function SaveRow({ disabled, onRevert, onSave }: { disabled: boolean; onRevert(): void; onSave(): Promise<void> }) {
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
      <Button size="sm" variant="primary" icon={Upload} disabled={disabled} onClick={onSave}>
        Save and deploy
      </Button>
    </motion.div>
  );
}

/** What the serving deployment fetched, with Fetch again; right-click for the rest. */
function Fetched({ fn }: { fn: FunctionView }) {
  const code = fn.code;
  const running = code?.artifact ? `${code.artifact.name || "a component"}, ${bytes(code.artifact.size ?? 0, 1)}` : `${code?.files?.length ?? 0} ${code?.files?.length === 1 ? "file" : "files"}`;
  const Icon = sourceKind(fn.spec.source) === "oci" ? Package : GitBranch;
  const busy = !!fn.latest && BUSY_STATES.has(fn.latest.state);
  const failed = fn.latest?.state === "failed";
  const again = () => api.redeploy(fn.id).then(() => undefined, (e) => toast({ title: "Couldn't fetch again", description: errorText(e), tone: "danger" }));
  const onContextMenu = useContextMenu(() => [
    { kind: "item", label: "Fetch again and deploy", icon: RotateCw, onSelect: () => void again() },
    ...(code
      ? [
          { kind: "item" as const, label: "Open the deployment", icon: ExternalLink, onSelect: () => openDeployment(fn.id, code.deploymentId, "build") },
          { kind: "item" as const, label: "Copy where it came from", icon: Copy, onSelect: () => void copy(originText(code.origin), "source") },
        ]
      : []),
    { kind: "item", label: "View the code", icon: FileCode2, onSelect: () => getPanel()?.setTab("code") },
  ]);
  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the context menu repeats the buttons' actions
    <div onContextMenu={onContextMenu} className="flex min-h-11 items-center gap-2 rounded-md bg-surface-2 px-3 py-1.5 text-xs shadow-[0_0_0_1px_var(--color-line)]">
      <span className="grid size-4 shrink-0 place-items-center text-fg-subtle">{busy ? <SpinnerClassic size={13} /> : <Icon size={13} aria-hidden />}</span>
      <span className="min-w-0 flex-1">
        <span className="block truncate font-mono text-[11px] text-fg">{code ? originLabel(code.origin) : busy ? "Fetching the code…" : "Not fetched yet"}</span>
        <span className={failed ? "block truncate text-danger" : "block truncate text-fg-subtle"} title={failed ? fn.latest?.message : undefined}>
          {busy
            ? "A deployment is fetching it now"
            : failed
              ? `The last fetch failed: ${fn.latest?.message ?? "see its build log"}`
              : code
                ? `Running ${running} · fetched ${ago(code.origin.fetchedAt)}`
                : "Deploy to fetch it"}
        </span>
      </span>
      <Button size="sm" variant="ghost" icon={RotateCw} disabled={busy} onClick={again}>
        Fetch again
      </Button>
    </div>
  );
}
