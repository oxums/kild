// The Code tab of a function: the runner, the files (edited in VS Code, D122),
// Deploy (⌘S), the runner's check as code syncs in, then Test, Invocations,
// Logs, Connections and Config below. Edits are a draft kept per function while the page is open;
// Deploy saves them as a revision and deploys it (PUT /v1/functions/{id}).
// Where the runner takes one compiled component (f/wasm), a card with it is in
// place of the files (ArtifactCard.tsx); where Kild compiles that component from
// source (D363), the files open here too, with Compile (⌘S) beside Deploy
// (CompiledCode.tsx).
// Patterns: a single save-and-deploy action with the check inline (Cloudflare
// Workers quick editor, Val Town), test-invoke beside the code (AWS Lambda
// console test events), an invocations list with replay (Vercel/Netlify logs).
import { Braces, Cable, ChevronDown, ChevronRight, CircleAlert, CircleCheck, Download, FileCode2, FileDigit, FilePlus2, FileUp, Hammer, History, Play, ScrollText, Settings2, Star, Trash2, Undo2, Upload } from "lucide-react";
import { useCallback, useEffect, useRef, useState } from "react";
import { ApiError } from "@/api/api";
import { setSubTab, useSubTab } from "@/app/sub-tab";
import { mentionItem } from "@/assistant/mention-menu";
import { brandIcon } from "@/canvas/NodeIcon";
import type { Resource } from "@/api/types";
import { useNavigate } from "@tanstack/react-router";
import { AnimatePresence, motion } from "motion/react";
import { cn } from "@/lib/cn";
import { bytes } from "@/lib/format";
import { useSpring } from "@/lib/motion";
import { copyText } from "@/panel/CopyButton";
import { errorText } from "@/panel/ops";
import { openDeployment, takeFunctionFile, useOnSignal } from "@/panel/panel-store";
import { settingNode } from "@/settings/SettingLink";
import { getSetting, useSetting } from "@/settings/store";
import { Button, IconButton } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { useContextMenu } from "@/ui/context-menu";
import { EmptyState } from "@/ui/empty-state";
import { Field, Input } from "@/ui/input";
import { Select } from "@/ui/select";
import { Skeleton } from "@/ui/skeleton";
import { SpinnerClassic, SpinnerFill } from "@/ui/spinners";
import type { MenuEntry } from "@/ui/menu-types";
import { Tabs } from "@/ui/tabs";
import { toast } from "@/ui/toast";
import { Tip } from "@/ui/tooltip";
import { functionsApi, type FunctionCheck, type FnArtifact, type FunctionRunnerView, type FunctionView, type Spec } from "./api";
import { ArtifactCard, ComponentMisfit, FilesMisfit, type Back } from "./ArtifactCard";
import { dropUpload, startUpload } from "./artifact";
import { startCompile, useCompile, useCompileOnSave, useComponent, useToolchains } from "./compile";
import { CompiledCode } from "./CompiledCode";
import type { CompileActions } from "./CompileBar";
import { countsByFile, saveAction, wasmLanguages, type Counts } from "./compile-logic";
import type { Diagnostic } from "./compile-stream";
import { ConfigPanel } from "./ConfigPanel";
import { ConnectionsPanel } from "./ConnectionsPanel";
import { Exports } from "./Exports";
import { ImportsPanel, type Uses } from "./ImportsPanel";
import { InvocationsPanel } from "./InvocationsPanel";
import { downloadFnFile } from "./BinaryFile";
import { addFiles, afterUpload, BUSY_STATES, cleanSource, compiles, fileOf, fileSize, forRunner, freshName, hasRefs, isBinary, isDirty, isRef, keepContents, pathError, removeFile, renameFile, sourceKind, takesComponent, withCode, withComponent, withStarter } from "./logic";
import { withFile } from "./code";
import { FetchedCode } from "./FetchedCode";

const VSCodeIcon = brandIcon("vscode");
import { FunctionLogs } from "./FunctionLogs";
import { putFunction, useFunction, useFunctionLive, useRunners } from "./queries";
import { TestPanel, emptyTest, type TestState } from "./TestPanel";
import { openFunctionEditor, useWorkcopySync, workcopyApi } from "./workcopy";

type Sub = "test" | "invocations" | "logs" | "connections" | "config";
const subs = [
  { value: "test" as const, label: "Test", icon: Play },
  { value: "invocations" as const, label: "Invocations", icon: History },
  { value: "logs" as const, label: "Logs", icon: ScrollText },
  { value: "connections" as const, label: "Connections", icon: Cable },
  { value: "config" as const, label: "Triggers & limits", icon: Settings2 },
];

/** Unsaved edits per function, kept while the page is open (switching tabs or panels keeps them). seen: the function as last looked at, so an upload that finished meanwhile still joins them. */
const drafts = new Map<string, { spec: Spec; base: number; runner?: string; seen: FunctionView }>();

/** What a function that was a component starts over with: enough to answer, on any runner of JavaScript. */
const FIRST_FILE = {
  path: "index.js",
  content: `// Answers every request with JSON. Edit and deploy (⌘S).
export default {
  async fetch(req) {
    return Response.json({ hello: "world", path: new URL(req.url).pathname });
  },
};
`,
};

export function FunctionTab({ envId, resource }: { envId: string; resource: Resource }) {
  const { data: fn, isPending, error, refetch, isFetchedAfterMount } = useFunction(resource.id);
  useFunctionLive(envId, resource.id);
  if (isPending)
    return (
      <div className="flex flex-col gap-3">
        <Skeleton className="h-11 rounded-md" />
        <Skeleton className="h-[360px] rounded-[12px]" />
      </div>
    );
  if (error || !fn)
    return (
      <EmptyState
        icon={FileCode2}
        title="Couldn't load the function"
        body={errorText(error)}
        action={
          <Button size="sm" onClick={() => refetch()}>
            Try again
          </Button>
        }
      />
    );
  return <Editor key={fn.id} envId={envId} fn={fn} fresh={isFetchedAfterMount} />;
}

type Check = { state: "idle" | "checking" | "done"; result?: FunctionCheck; error?: string };

function Editor({ envId, fn, fresh }: { envId: string; fn: FunctionView; fresh: boolean }) {
  const kept = drafts.get(fn.id);
  const [draft, putDraft] = useState<Spec>(kept?.spec ?? fn.spec);
  // The server answers without the files' contents: the ones already here stay.
  const setDraft = useCallback((next: Spec | ((d: Spec) => Spec)) => putDraft((d) => keepContents(typeof next === "function" ? next(d) : next, d)), []);
  const [base, setBase] = useState(kept?.base ?? fn.revision);
  const [runner, setRunner] = useState<string | undefined>(kept?.runner);
  const asked = useSubTab(fn.id, "code");
  const sub: Sub = subs.find((s) => s.value === asked)?.value ?? "test";
  const setSub = (s: Sub) => setSubTab(fn.id, "code", s);
  const [toolsOpen, setToolsOpen] = useState(() => getSetting("ui.functions.tools_open"));
  const toolsSpring = useSpring("snappy");
  const [test, setTest] = useState<TestState>(emptyTest);
  const [check, setCheck] = useState<Check>({ state: "idle" });
  const height = useSetting("ui.functions.editor.height");
  const checkDelay = useSetting("ui.functions.check_delay");
  const { data: runners, isPending: runnersPending } = useRunners();

  // A newer function from the server (a deploy finished, someone else saved): take it unless we have edits.
  const [seen, setSeen] = useState(kept?.seen ?? fn);
  if (seen !== fn) {
    setSeen(fn);
    // A new component joins unsaved trigger edits; only while they are based on what we saw last, so nothing of someone else's is lost.
    const next = runner ? undefined : !isDirty(draft, seen.spec) ? fn.spec : base === seen.revision ? afterUpload(draft, seen.spec, fn.spec) : undefined;
    if (next) {
      setDraft(next);
      setBase(fn.revision);
    }
  }
  const dirty = isDirty(draft, fn.spec) || (!!runner && runner !== fn.runner);
  // The draft is also your working copy on the server: the VS Code editor shows and edits the same code (D122).
  const workcopy = useWorkcopySync(envId, fn, fresh, draft, setDraft);

  useEffect(() => {
    if (dirty) drafts.set(fn.id, { spec: draft, base, runner, seen });
    else drafts.delete(fn.id);
  }, [dirty, draft, base, runner, seen, fn.id]);

  const files = draft.files ?? [];
  const runnerId = runner ?? fn.runner;
  const runnerView = runners?.find((r) => r.id === runnerId);
  const savedRunner = runners?.find((r) => r.id === fn.runner);
  const compiled = compiles(runnerView, draft);
  // Compiled code shows more than a list: until the runners say which it is, neither does.
  const written = !!draft.preset && draft.tier !== "process";
  const unsure = runnersPending && written;
  useToolchains(written); // asked for with the runners, so that the toolchain's row is there from the start
  const component = !compiled && takesComponent(runnerView, draft, fn.code);
  const fetched = sourceKind(draft.source) !== "manual";
  // The code and the picked runner don't go together: the notice says so, with the ways on and the way back.
  const misfit = component ? !fetched && !draft.artifact && !takesComponent(savedRunner, fn.spec, fn.code) : !!draft.artifact || sourceKind(draft.source) === "oci";
  const blocked = misfit ? "This runner can't run the function's code: pick a way below first" : component && !fetched && (!draft.artifact || files.length) ? "Upload a component first: this runner needs one" : undefined;

  // The runner checks the code once typing stops (bundling and imports, or the build plan).
  useEffect(() => {
    if (!dirty || blocked || checkDelay <= 0) return;
    const ac = new AbortController();
    const t = setTimeout(() => {
      setCheck((c) => ({ ...c, state: "checking" }));
      functionsApi.check(fn.id, { spec: forRunner(draft, component), runner }, ac.signal).then(
        (result) => setCheck({ state: "done", result }),
        (e) => !ac.signal.aborted && setCheck({ state: "done", error: errorText(e) }),
      );
    }, checkDelay);
    return () => {
      clearTimeout(t);
      ac.abort();
    };
  }, [dirty, blocked, component, draft, runner, checkDelay, fn.id]);

  const shownCheck: Check = dirty && !blocked && checkDelay > 0 ? check : { state: "idle" };
  const latest = fn.latest;
  const busy = !!latest && BUSY_STATES.has(latest.state);

  const deploy = async (overwrite = false) => {
    try {
      const res = await functionsApi.save(fn.id, { spec: forRunner(draft, component), runner, baseRevision: overwrite ? 0 : base, deploy: true });
      putFunction(res.function);
      drafts.delete(fn.id);
      setDraft(res.function.spec);
      setBase(res.function.revision);
      setRunner(undefined);
      for (const w of res.warnings ?? []) toast({ title: "Deployed with a warning", description: w, tone: "info" });
    } catch (e) {
      if (e instanceof ApiError && e.code === "function_changed")
        return void toast({
          title: "Someone else saved this function",
          description: "Your edits are kept. Overwrite their version with yours, or reload theirs (your edits are dropped).",
          tone: "danger",
          duration: Infinity,
          action: { label: "Overwrite", onClick: () => void deploy(true) },
        });
      const gone = e instanceof ApiError && e.code === "function_code_gone";
      toast({ title: "Couldn't deploy", description: errorText(e), tone: "danger", ...(gone && { duration: Infinity, action: { label: "Reload theirs", onClick: () => void workcopy.reload().catch((x) => toast({ title: "Couldn't load the code", description: errorText(x), tone: "danger" })) } }) });
    }
  };

  // While a runner is only picked, an upload is checked for that one and joins the draft: Deploy sends all of it at once.
  const sendComponent = (f: File) => void startUpload(fn, f, runnerView?.maxArtifactBytes, runner);
  const takeComponent = (a: FnArtifact) => setDraft((d) => withComponent(d, a));
  const pickRunner = (id?: string) => {
    dropUpload(fn.id); // it was for the runner picked until now
    setRunner(id === fn.runner ? undefined : id);
  };

  const discard = async () => {
    if (!(await confirm({ title: "Discard your edits?", body: "The editor goes back to the deployed code. This can't be undone.", confirmLabel: "Discard", danger: true }))) return;
    dropUpload(fn.id);
    setDraft(fn.spec);
    setBase(fn.revision);
    setRunner(undefined);
    drafts.delete(fn.id);
  };

  const openVSCode = (path?: string) => {
    // Nothing of the new files is on the server while the saved function is still a component.
    if (fn.spec.artifact) return void toast({ title: "Deploy these files first", description: "VS Code opens the function as it is saved, which is still the component. Deploy, then open it.", tone: "info" });
    void openFunctionEditor(fn.id, workcopy.flush, path);
  };

  // Upload files (button, drop on the code, or Replace on a binary file): anything not text is kept as bytes (D121).
  const picker = useRef<HTMLInputElement>(null);
  const replacing = useRef<string | undefined>(undefined);
  const pickFiles = (replace?: string) => {
    replacing.current = replace;
    picker.current?.click();
  };
  const upload = async (list: readonly File[], replace?: string) => {
    if (!list.length) return;
    const named = list.map((f, i) => ({ f, path: replace && i === 0 ? replace : f.name }));
    const bad = named.map((n) => n.path && pathError(n.path, files.filter((f) => f.path !== n.path))).find(Boolean);
    if (bad) return void toast({ title: "Couldn't add the file", description: bad, tone: "danger" });
    const over = replace ? [] : named.filter((n) => files.some((f) => f.path === n.path)).map((n) => n.path);
    if (over.length && !(await confirm({ title: over.length === 1 ? `Replace ${over[0]}?` : `Replace ${over.length} files?`, body: `${over.join(", ")} ${over.length === 1 ? "is" : "are"} replaced by the upload with your next deploy.`, confirmLabel: "Replace", danger: true }))) return;
    try {
      const added = await Promise.all(named.map(async (n) => fileOf(n.path, new Uint8Array(await n.f.arrayBuffer()))));
      setDraft((d) => addFiles(d, added));
    } catch (e) {
      toast({ title: "Couldn't read the file", description: `${errorText(e)}. Check that the file still exists and can be read, then upload it again.`, tone: "danger" });
    }
  };

  // Code that Kild compiles (D363). An uploaded component says what it uses too.
  const onSave = useCompileOnSave();
  const compile = useCompile(fn.id);
  const reported = useComponent(fn, !runner && (compiled || (component && !!draft.artifact && draft.artifact.digest === fn.spec.artifact?.digest)));
  const running: Uses = { component: reported.data, of: "the component that runs now", isPending: reported.isLoading, error: reported.error, refetch: reported.refetch };
  const lastCompile = compile?.shown?.result.component;
  const sent = compile?.shown?.sent;
  const behind = !!compile?.run || (!!sent && (sent.size !== files.length || files.some((f) => !isRef(f) && sent.get(f.path) !== f.content)));
  // A file somebody mentioned opens here, also when this tab is just opening.
  const [at, setAt] = useState<{ path?: string; jump?: { to: Diagnostic; n: number } }>(() => ({ path: takeFunctionFile(fn.id) }));
  useOnSignal("function.file", () => {
    const path = takeFunctionFile(fn.id);
    if (path) setAt({ path });
  });
  const openPath = [at.path, draft.entry, files[0]?.path].find((p) => files.some((f) => f.path === p)) ?? "";
  const canCompile = compiled && !runner && !hasRefs(draft); // the editor below is still loading them
  const canDeploy = !blocked && (dirty || (compiled && !busy)); // a start or a save without a deploy leaves nothing edited, and still has to go live
  const agent = (path: string) => mentionItem({ kind: "file", id: path, name: path, environmentId: envId, resourceId: fn.id, resource: fn.name });
  const compileActions: CompileActions = {
    agent,
    compile: () => canCompile && void startCompile(fn.id, draft),
    deploy: () => void deploy(),
    noDeploy: canDeploy ? undefined : "A deploy is running",
    jump: (d) =>
      files.some((f) => f.path === d.file)
        ? setAt((a) => ({ path: d.file, jump: { to: d, n: (a.jump?.n ?? 0) + 1 } }))
        : void toast({ title: `${d.file} is not in the function any more`, description: "It was renamed or deleted since the compile. Compile again to see what is left.", tone: "info" }),
  };
  // A new or renamed file is the one to look at next.
  const changeFiles = (s: Spec) => {
    const added = s.files?.find((f) => !files.some((x) => x.path === f.path));
    if (added) setAt({ path: added.path });
    setDraft(s);
  };

  /** Puts a language's first files in place of the component. Saved at once and not deployed; with a runner only picked it joins the draft, like an upload. */
  const writeHere = async (language: string) => {
    const label = wasmLanguages[language] ?? language;
    const ok = await confirm({
      title: `Write this function in ${label}?`,
      body: `A small ${label} example that you then change takes the place of ${files.length ? "its files" : "the component"}. What runs now keeps running until you deploy, and a rollback brings it back.`,
      confirmLabel: "Start writing",
      danger: true,
    });
    if (!ok) return;
    try {
      const next = withStarter(draft, language, await functionsApi.starter(language, fn.name));
      dropUpload(fn.id);
      if (runner) return setDraft(next);
      const res = await functionsApi.save(fn.id, { spec: next, baseRevision: base, deploy: false });
      await workcopyApi.discard(fn.id).catch(() => undefined); // one from before the component would come back over the new files
      putFunction(res.function);
      drafts.delete(fn.id);
      setDraft(res.function.spec);
      setBase(res.function.revision);
    } catch (e) {
      toast({ title: "Couldn't start the code here", description: `${errorText(e)} Nothing was changed.`, tone: "danger" });
    }
  };

  const codeEdited = isDirty(draft, withCode(draft, fn.spec));
  const back: Back | undefined = runner
    ? { name: savedRunner?.name ?? "the runner it is on", onBack: () => pickRunner() }
    : codeEdited
      ? { name: "the saved code", onBack: () => setDraft(withCode(draft, fn.spec)) }
      : undefined;

  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- tab-wide ⌘S deploys or compiles; the buttons are the pointer and keyboard path
    <div
      className="flex flex-col gap-3"
      onKeyDown={(e) => {
        if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === "s") {
          e.preventDefault();
          if (saveAction(e.shiftKey, canCompile, onSave) === "deploy") {
            if (canDeploy && !e.repeat) void deploy();
          } else if (!e.repeat) compileActions.compile();
        }
      }}
    >
      <div className="flex min-h-11 items-center gap-2">
        <RunnerSelect runners={runners} value={runnerId} onChange={pickRunner} />
        {/* Of the deployed component, so not while another runner is picked. */}
        <Exports exports={runner || compiled ? undefined : fn.exports} />
        <span className="flex-1" />
        <IconButton label="Discard edits" icon={Undo2} size="icon-sm" disabled={!dirty} onClick={discard} />
        {compiled && (
          <Tip content={runner ? "Deploy once on this runner first" : "Compile the code as it is here, saved or not"} shortcut={canCompile && onSave ? ["mod", "s"] : undefined}>
            <Button size="sm" icon={Hammer} disabled={!canCompile} onClick={compileActions.compile}>
              Compile
            </Button>
          </Tip>
        )}
        <Tip content={!dirty && compiled ? (busy ? "A deploy is running" : "Deploy the saved code") : !dirty ? `Nothing to deploy: ${component ? "upload a component, or edit a trigger first" : "edit the code or a trigger first"}` : (blocked ?? "Save as a revision and deploy")} shortcut={canDeploy ? (canCompile && onSave ? ["mod", "shift", "s"] : ["mod", "s"]) : undefined}>
          <Button variant="primary" size="sm" icon={Upload} disabled={!canDeploy} onClick={() => deploy()}>
            Deploy
          </Button>
        </Tip>
      </div>
      {fn.runnerError && <RunnerNotice text={fn.runnerError} />}
      {runnerView && !runnerView.available && runnerView.unavailableReason && <RunnerNotice text={runnerView.unavailableReason} id={runnerView.id} />}

      <input
        ref={picker}
        type="file"
        multiple
        hidden
        onChange={(e) => {
          void upload([...(e.target.files ?? [])], replacing.current);
          e.target.value = "";
        }}
      />
      {misfit && component ? (
        <FilesMisfit
          id={fn.id}
          runner={runnerView}
          edited={codeEdited}
          back={back}
          onFile={sendComponent}
          onKept={takeComponent}
          onRef={(ref) => {
            dropUpload(fn.id);
            setDraft({ ...draft, source: { kind: "oci", ref }, files: undefined, entry: undefined, preset: undefined });
          }}
          onWrite={writeHere}
        />
      ) : misfit ? (
        <ComponentMisfit
          runner={runnerView?.name ?? "This runner"}
          back={back}
          // A runner of images (f/oci) has no files to start with.
          onStart={runnerView?.tier === "isolate" || runnerView?.presets?.length ? () => setDraft({ ...draft, source: undefined, artifact: undefined, files: [FIRST_FILE], entry: FIRST_FILE.path }) : undefined}
        />
      ) : fetched ? (
        // Code from a repository, a build or a registry (D121): what the deployment fetched, read-only.
        <FetchedCode
          fn={fn}
          spec={draft}
          component={component}
          height={height}
          onEditCopy={(code) => setDraft({ ...draft, source: cleanSource({ ...draft.source, kind: "manual" }), files: component ? undefined : code?.files, entry: component ? undefined : code?.entry, artifact: component ? code?.artifact : undefined })}
          onManual={() => setDraft({ ...draft, source: cleanSource({ ...draft.source, kind: "manual" }) })}
        />
      ) : component ? (
        <ArtifactCard fn={fn} spec={draft} runner={runnerView} joins={!!runner} onFile={sendComponent} onKept={takeComponent} onKeep={() => setDraft(withCode(draft, fn.spec))} onWrite={writeHere} uses={reported.isEnabled ? running : undefined}>
          <CheckBar check={shownCheck} dirty={dirty} fn={fn} busy={busy} />
        </ArtifactCard>
      ) : draft.image && !files.length ? (
        <Field label="Image" htmlFor="k-fn-image" hint="It serves HTTP on $PORT (8080 unless set). Kild calls it for every trigger.">
          <Input id="k-fn-image" mono value={draft.image} onChange={(e) => setDraft({ ...draft, image: e.target.value })} />
        </Field>
      ) : unsure ? (
        <>
          {/* As tall as what comes: the files (a title and 32px each, at most 256px), the editor, and the two lines below it. */}
          <Skeleton className="rounded-[12px]" style={{ height: 36 + Math.min(8 + 32 * files.length, 256) + height + 37 + 28 }} />
          <Skeleton className="h-9 rounded-[12px]" />
        </>
      ) : (
        // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- dropping files is a shortcut; Upload files is the keyboard path
        <section
          className="overflow-hidden rounded-[12px] bg-surface shadow-[0_0_0_1px_var(--color-line)]"
          aria-label="Code"
          onDragOver={(e) => e.dataTransfer.types.includes("Files") && e.preventDefault()}
          onDrop={(e) => {
            if (!e.dataTransfer.files.length) return;
            e.preventDefault();
            void upload([...e.dataTransfer.files]);
          }}
        >
          <FileList
            id={fn.id}
            agent={agent}
            spec={draft}
            onOpen={openVSCode}
            onUpload={pickFiles}
            onChange={compiled ? changeFiles : setDraft}
            here={compiled ? { path: openPath, counts: countsByFile(compile?.shown?.diagnostics ?? []), dimmed: behind, onOpen: (path) => setAt({ path }) } : undefined}
          />
          {compiled ? (
            <CompiledCode id={fn.id} spec={draft} setSpec={setDraft} path={openPath} jump={at.jump} state={compile} dimmed={behind} actions={compileActions} />
          ) : (
            <div className="border-t border-line p-2">
              <Button variant="primary" size="lg" icon={VSCodeIcon} onClick={() => openVSCode()} className="w-full">
                Open in VS Code
              </Button>
            </div>
          )}
          <CheckBar check={shownCheck} dirty={dirty} fn={fn} busy={busy} compiled={compiled} />
        </section>
      )}
      {compiled && <ImportsPanel card chips uses={lastCompile ? { component: lastCompile, of: "the last compile" } : running} empty="Compile once to see it" />}

      <div className="@container flex items-center gap-1">
        <Tabs
          value={sub}
          onChange={(v) => {
            setSub(v);
            setToolsOpen(true);
          }}
          items={subs}
          aria-label="Function tools"
          // Five labels fit the panel's own width without their icons; in a narrower one they scroll sideways, never cut or wrapped.
          className="min-w-0 flex-1 [&_svg]:hidden @[32rem]:[&_svg]:block @max-[25rem]:overflow-x-auto @max-[25rem]:overflow-y-hidden @max-[25rem]:[scrollbar-width:none] [&>button]:shrink-0"
        />
        <IconButton
          label={toolsOpen ? "Collapse the tools" : "Show the tools"}
          icon={ChevronDown}
          size="icon-sm"
          aria-expanded={toolsOpen}
          onClick={() => setToolsOpen((o) => !o)}
          className={cn("shrink-0 transition-transform duration-200", !toolsOpen && "-rotate-90")}
        />
      </div>
      <AnimatePresence initial={false}>
        {toolsOpen && (
          <motion.div key="tools" initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={toolsSpring} className="-mx-1 overflow-hidden px-1">
      {sub === "test" && <TestPanel fn={fn} spec={draft} runner={savedRunner} dirty={dirty} state={test} setState={setTest} />}
      {sub === "invocations" && (
        <InvocationsPanel
          fn={fn}
          onReplay={(t) => {
            setTest(t);
            setSub("test");
          }}
          onLogs={() => setSub("logs")}
        />
      )}
      {sub === "logs" && <FunctionLogs fn={fn} />}
      {sub === "connections" && <ConnectionsPanel envId={envId} fn={fn} />}
      {sub === "config" && <ConfigPanel envId={envId} fn={fn} spec={draft} setSpec={setDraft} runner={runnerView} />}
          </motion.div>
        )}
      </AnimatePresence>
    </div>
  );
}

/** Why the runner cannot run the function, and the way to its page, which has the fix. */
function RunnerNotice({ text, id }: { text: string; id?: string }) {
  const navigate = useNavigate();
  return (
    <div className="flex items-start gap-3 rounded-md bg-warning/10 px-3 py-2 text-xs text-warning">
      <p className="min-w-0 flex-1 text-pretty break-words select-text">{settingNode(text)}</p>
      <Button size="xs" onClick={() => void (id ? navigate({ to: "/components/$id", params: { id } }) : navigate({ to: "/components" }))}>
        {id ? "Open runner" : "Open components"}
      </Button>
    </div>
  );
}

function RunnerSelect({ runners, value, onChange }: { runners: FunctionRunnerView[] | undefined; value: string | undefined; onChange(id: string): void }) {
  const items = (runners ?? []).map((r) => ({
    value: r.id,
    label: r.name,
    description: `${r.component} · ${r.artifacts ? "runs WebAssembly" : r.tier === "isolate" ? "runs your code in its own runtime" : r.tier === "process" ? "builds a container" : "not answering"}${r.error ? ` · ${r.error}` : ""}`,
    badge: r.error ? "down" : !r.available ? "not installed" : r.isDefault ? "default" : undefined,
    badgeTone: r.error || !r.available ? ("warn" as const) : ("neutral" as const),
  }));
  return <Select aria-label="Runner" className="w-56 min-w-0 shrink" value={value} onChange={onChange} items={items} placeholder={runners ? "No runner set up" : "Loading runners…"} />;
}

/** The deployed state, in the editor's status bar: opens the deployment. */
function DeployState({ fn, busy }: { fn: FunctionView; busy: boolean }) {
  const d = fn.latest;
  if (!d) return <span className="min-w-0 flex-1 truncate text-fg-subtle">Not deployed yet</span>;
  const failed = d.state === "failed" || d.state === "crashed";
  return (
    <button
      type="button"
      onClick={() => openDeployment(fn.id, d.id)}
      className={cn("k-ring -mx-1 flex h-5 min-w-0 items-center gap-1.5 rounded-xs px-1 transition-colors hover:bg-tint/[0.05]", failed ? "text-danger" : busy ? "text-building" : "text-fg-subtle")}
    >
      {busy ? <SpinnerClassic size={11} /> : failed ? <CircleAlert size={12} aria-hidden /> : <CircleCheck size={12} aria-hidden className="text-live" />}
      <span className="truncate tabular">
        {busy ? `Deploying revision ${d.revision}…` : failed ? `Revision ${d.revision} failed` : `Revision ${fn.serving?.revision ?? d.revision} serving`}
      </span>
    </button>
  );
}

/** compiled: only a compile knows whether the code is right, so this says no more than that it is not live yet. */
function CheckBar({ check, dirty, fn, busy, compiled }: { check: Check; dirty: boolean; fn: FunctionView; busy: boolean; compiled?: boolean }) {
  const errs = check.result?.errors ?? [];
  const warns = check.result?.warnings ?? [];
  const all = [...errs.map((m) => `Error: ${m}`), ...warns.map((m) => `Warning: ${m}`), ...(check.error ? [`Couldn't check: ${check.error}`] : [])];
  const text = !dirty
    ? fn.serving
      ? `Deployed revision ${fn.serving.revision}`
      : "Not deployed"
    : check.state === "checking"
      ? "Checking…"
      : check.error
        ? `Couldn't check: ${check.error}`
        : errs.length
          ? errs[0]!
          : warns.length
            ? warns[0]!
            : compiled
              ? "Edited, not deployed yet"
              : check.state === "done"
                ? "No problems found"
                : "Edited";
  const tone = errs.length || check.error ? "text-danger" : warns.length ? "text-warning" : "text-fg-subtle";
  if (!dirty)
    return (
      <div className="flex h-7 items-center gap-2 border-t border-line px-3 text-2xs">
        <DeployState fn={fn} busy={busy} />
      </div>
    );
  return (
    <div className="flex h-7 items-center gap-2 border-t border-line px-3 text-2xs">
      <span className="grid size-3 place-items-center" aria-hidden>
        {check.state === "checking" ? <SpinnerFill size={11} /> : errs.length ? <CircleAlert size={12} className="text-danger" /> : <Braces size={12} className="text-fg-faint" />}
      </span>
      <Tip content={all.length ? all.join("\n") : undefined}>
        <span className={cn("min-w-0 flex-1 truncate", tone)}>{text}</span>
      </Tip>
      {all.length > 1 && <span className="shrink-0 text-fg-subtle tabular">{all.length} problems</span>}
    </div>
  );
}

/** Files that open in the tab's own editor (D363): which one is open, and each one's problems. */
interface Here {
  path: string;
  counts: ReadonlyMap<string, Counts>;
  dimmed: boolean;
  onOpen(path: string): void;
}

// The function's files as a Finder-style list. Editing happens in VS Code
// (D122): a row opens it at that file, or in the editor below for code that Kild
// compiles; the menu renames, sets the entry, downloads, replaces or deletes.
function FileList({ id, spec, agent, onOpen, onChange, onUpload, here }: { id: string; spec: Spec; /** Its entry "Mention to agent". */ agent(path: string): MenuEntry; onOpen(path?: string): void; onChange(s: Spec): void; onUpload(replace?: string): void; here?: Here }) {
  const files = spec.files ?? [];
  const spring = useSpring("snappy");
  const [renaming, setRenaming] = useState<string | null>(null);
  const [name, setName] = useState("");
  const err = renaming !== null ? pathError(name, files, renaming || undefined) : undefined;
  const total = files.reduce((n, f) => n + fileSize(f), 0);

  const add = () => {
    const p = freshName(files, spec.entry);
    onChange({ ...spec, files: [...files, { path: p, content: "" }], entry: spec.entry || p });
    setRenaming(p);
    setName(p);
  };
  const commit = () => {
    if (err && name.trim() !== renaming) toast({ title: "Kept the old name", description: err, tone: "info" });
    if (renaming && !err && name.trim() !== renaming) onChange(renameFile(spec, renaming, name.trim()));
    setRenaming(null);
  };
  const remove = async (p: string) => {
    if (files.length <= 1) return toast({ title: "A function needs at least one file", description: "Add another file first, then delete this one.", tone: "info" });
    if (!(await confirm({ title: `Delete ${p}?`, body: "It is removed from the function with your next deploy.", confirmLabel: "Delete", danger: true }))) return;
    onChange(removeFile(spec, p));
  };
  const menu = (f: (typeof files)[number]): MenuEntry[] => {
    const p = f.path;
    const bin = isBinary(f);
    return [
      ...(here ? [{ kind: "item" as const, label: "Open", icon: FileCode2, onSelect: () => here.onOpen(p) }] : []),
      { kind: "item", label: "Open in VS Code", icon: VSCodeIcon, onSelect: () => onOpen(p) },
      agent(p),
      { kind: "separator" },
      { kind: "item", label: "Rename", icon: FileCode2, onSelect: () => (setRenaming(p), setName(p)) },
      { kind: "item", label: "Make it the entry file", icon: Star, disabled: spec.entry === p ? "It is the entry file" : bin ? "A binary file can't be the entry: import it from a .ts or .js file" : false, onSelect: () => onChange({ ...spec, entry: p }) },
      bin
        ? { kind: "item", label: "Download", icon: Download, onSelect: () => void withFile(id, f, downloadFnFile) }
        : { kind: "item", label: "Copy contents", icon: Braces, onSelect: () => void withFile(id, f, (x) => copyText(x.content, p)) },
      { kind: "item", label: bin ? "Replace with an upload…" : "Upload files…", icon: FileUp, onSelect: () => onUpload(bin ? p : undefined) },
      { kind: "separator" },
      { kind: "item", label: "Delete", icon: Trash2, danger: true, onSelect: () => void remove(p) },
    ];
  };

  return (
    <div>
      <div className="flex h-9 items-center gap-1 border-b border-line pr-1.5 pl-3">
        <span className="text-xs font-medium text-fg">Files</span>
        <span className="text-2xs text-fg-subtle tabular">
          {files.length} · {bytes(total, 1)}
        </span>
        <span className="flex-1" />
        {here && <IconButton label="Open in VS Code" icon={VSCodeIcon} size="icon-sm" onClick={() => onOpen(here.path)} />}
        <IconButton label="New file" icon={FilePlus2} size="icon-sm" onClick={add} />
        <Tip content="Upload files: binary files (.wasm, data) are kept as they are. You can also drop files here.">
          <IconButton label="Upload files" icon={FileUp} size="icon-sm" onClick={() => onUpload()} />
        </Tip>
      </div>
      <ul className="flex max-h-64 flex-col overflow-y-auto p-1" aria-label="Files">
        <AnimatePresence initial={false}>
          {files.map((f) => (
            <motion.li key={f.path} layout="position" initial={{ opacity: 0, y: -4 }} animate={{ opacity: 1, y: 0 }} exit={{ opacity: 0, transition: { duration: 0.1 } }} transition={spring}>
              {renaming === f.path ? (
                <input
                  autoFocus
                  title={err}
                  aria-label="File name"
                  value={name}
                  onChange={(e) => setName(e.target.value)}
                  onBlur={commit}
                  onKeyDown={(e) => {
                    if (e.key === "Enter") commit();
                    if (e.key === "Escape") setRenaming(null);
                  }}
                  className={cn("k-ring h-8 w-full rounded-sm bg-surface-2 px-2.5 font-mono text-xs text-fg outline-none", err && "shadow-[0_0_0_1px_var(--color-danger)]")}
                />
              ) : (
                <FileRow path={f.path} size={bytes(fileSize(f), 1)} binary={isBinary(f)} entry={spec.entry === f.path} here={here} onOpen={() => (here ? here.onOpen(f.path) : onOpen(f.path))} onRename={() => (setRenaming(f.path), setName(f.path))} menu={() => menu(f)} />
              )}
            </motion.li>
          ))}
        </AnimatePresence>
      </ul>
    </div>
  );
}

const countWords = (n: Counts) => [n.errors && `${n.errors} ${n.errors === 1 ? "error" : "errors"}`, n.warnings && `${n.warnings} ${n.warnings === 1 ? "warning" : "warnings"}`].filter(Boolean).join(", ");

function FileRow({ path, size, binary, entry, here, onOpen, onRename, menu }: { path: string; size: string; binary: boolean; entry: boolean; here?: Here; onOpen(): void; onRename(): void; menu: () => MenuEntry[] }) {
  const onContextMenu = useContextMenu(menu);
  const Icon = binary ? FileDigit : FileCode2;
  const n = here?.counts.get(path);
  const open = here?.path === path;
  return (
    <button
      type="button"
      aria-current={open || undefined}
      onClick={onOpen}
      onDoubleClick={onRename}
      onContextMenu={onContextMenu}
      title={binary ? `${path}: binary, kept as it is` : here ? `Open ${path}` : `Open ${path} in VS Code`}
      className={cn("k-ring group flex h-8 w-full items-center gap-2.5 rounded-sm px-2.5 text-left transition-[background-color,scale] duration-[calc(140ms*var(--k-dur,1))] hover:bg-tint/[0.05] active:scale-[0.99]", open && "bg-tint/[0.06]")}
    >
      <Icon size={14} className={cn("shrink-0", entry ? "text-accent" : "text-fg-subtle")} aria-hidden />
      <span className="min-w-0 truncate font-mono text-xs text-fg">{path}</span>
      {entry && <span className="shrink-0 rounded-full bg-accent/12 px-1.5 py-px text-[10px] font-medium text-accent">entry</span>}
      {binary && <span className="shrink-0 rounded-full bg-tint/[0.07] px-1.5 py-px text-[10px] font-medium text-fg-muted">binary</span>}
      <span className="flex-1" />
      {n && (
        <span
          title={countWords(n)}
          className={cn("min-w-4 shrink-0 rounded-full px-1.5 py-px text-center text-[10px] font-medium tabular transition-opacity duration-150", n.errors ? "bg-danger/12 text-danger" : "bg-warning/12 text-warning", here?.dimmed && "opacity-50")}
        >
          <span aria-hidden>{n.errors || n.warnings}</span>
          <span className="sr-only">{countWords(n)}</span>
        </span>
      )}
      <span className="shrink-0 text-2xs text-fg-subtle tabular">{size}</span>
      <ChevronRight size={13} aria-hidden className="shrink-0 -translate-x-1 text-fg-faint opacity-0 transition-[opacity,translate] duration-[calc(160ms*var(--k-dur,1))] group-hover:translate-x-0 group-hover:opacity-100 group-focus-visible:translate-x-0 group-focus-visible:opacity-100" />
    </button>
  );
}
