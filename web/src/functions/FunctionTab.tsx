// The Code tab of a function: the runner, the files and the editor, Deploy
// (⌘S), the runner's check as you type, then Test, Invocations, Logs and
// Config below. Edits are a draft kept per function while the page is open;
// Deploy saves them as a revision and deploys it (PUT /v1/functions/{id}).
// Patterns: a single save-and-deploy action with the check inline (Cloudflare
// Workers quick editor, Val Town), test-invoke beside the code (AWS Lambda
// console test events), an invocations list with replay (Vercel/Netlify logs).
import { Braces, CircleAlert, CircleCheck, FileCode2, FilePlus2, History, Play, ScrollText, Settings2, Star, Trash2, Undo2, Upload } from "lucide-react";
import { lazy, Suspense, useEffect, useRef, useState, type PointerEvent } from "react";
import { ApiError } from "@/api/api";
import type { Resource } from "@/api/types";
import { cn } from "@/lib/cn";
import { copyText } from "@/panel/CopyButton";
import { errorText } from "@/panel/ops";
import { openDeployment } from "@/panel/panel-store";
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
import { functionsApi, type FunctionCheck, type FunctionRunnerView, type FunctionView, type Spec } from "./api";
import { ConfigPanel } from "./ConfigPanel";
import { InvocationsPanel } from "./InvocationsPanel";
import { BUSY_STATES, freshName, isDirty, pathError, removeFile, renameFile, setContent } from "./logic";
import { FunctionLogs } from "./FunctionLogs";
import { putFunction, useFunction, useFunctionLive, useRunners } from "./queries";
import { TestPanel, emptyTest, type TestState } from "./TestPanel";

const CodeEditor = lazy(() => import("./CodeEditor"));

type Sub = "test" | "invocations" | "logs" | "config";
const subs = [
  { value: "test" as const, label: "Test", icon: Play },
  { value: "invocations" as const, label: "Invocations", icon: History },
  { value: "logs" as const, label: "Logs", icon: ScrollText },
  { value: "config" as const, label: "Triggers & limits", icon: Settings2 },
];

/** Unsaved edits per function, kept while the page is open (switching tabs or panels keeps them). */
const drafts = new Map<string, { spec: Spec; base: number; runner?: string }>();

export function FunctionTab({ envId, resource }: { envId: string; resource: Resource }) {
  const { data: fn, isPending, error, refetch } = useFunction(resource.id);
  useFunctionLive(envId, resource.id);
  if (isPending)
    return (
      <div className="flex flex-col gap-2">
        <Skeleton className="h-8 rounded-md" />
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
  return <Editor key={fn.id} envId={envId} fn={fn} />;
}

type Check = { state: "idle" | "checking" | "done"; result?: FunctionCheck; error?: string };

function Editor({ envId, fn }: { envId: string; fn: FunctionView }) {
  const kept = drafts.get(fn.id);
  const [draft, setDraft] = useState<Spec>(kept?.spec ?? fn.spec);
  const [base, setBase] = useState(kept?.base ?? fn.revision);
  const [runner, setRunner] = useState<string | undefined>(kept?.runner);
  const [file, setFile] = useState(() => draft.entry || draft.files?.[0]?.path || "");
  const [sub, setSub] = useState<Sub>("test");
  const [test, setTest] = useState<TestState>(emptyTest);
  const [check, setCheck] = useState<Check>({ state: "idle" });
  const [height, setHeight] = useState(() => getSetting("ui.functions.editor.height"));
  const checkDelay = useSetting("ui.functions.check_delay");
  const runners = useRunners().data;

  // A newer function from the server (a deploy finished, someone else saved): take it unless we have edits.
  const [seen, setSeen] = useState(fn);
  if (seen !== fn) {
    setSeen(fn);
    if (!isDirty(draft, seen.spec) && !runner) {
      setDraft(fn.spec);
      setBase(fn.revision);
    }
  }
  const dirty = isDirty(draft, fn.spec) || (!!runner && runner !== fn.runner);

  useEffect(() => {
    if (dirty) drafts.set(fn.id, { spec: draft, base, runner });
    else drafts.delete(fn.id);
  }, [dirty, draft, base, runner, fn.id]);

  // The runner checks the code once typing stops (bundling and imports, or the build plan).
  useEffect(() => {
    if (!dirty || checkDelay <= 0) return;
    const ac = new AbortController();
    const t = setTimeout(() => {
      setCheck((c) => ({ ...c, state: "checking" }));
      functionsApi.check(fn.id, { spec: draft, runner }, ac.signal).then(
        (result) => setCheck({ state: "done", result }),
        (e) => !ac.signal.aborted && setCheck({ state: "done", error: errorText(e) }),
      );
    }, checkDelay);
    return () => {
      clearTimeout(t);
      ac.abort();
    };
  }, [dirty, draft, runner, checkDelay, fn.id]);

  const shownCheck: Check = dirty && checkDelay > 0 ? check : { state: "idle" };
  const files = draft.files ?? [];
  const current = files.find((f) => f.path === file) ?? files[0];
  const runnerId = runner ?? fn.runner;
  const runnerView = runners?.find((r) => r.id === runnerId);
  const latest = fn.latest;
  const busy = !!latest && BUSY_STATES.has(latest.state);

  const deploy = async (overwrite = false) => {
    try {
      const res = await functionsApi.save(fn.id, { spec: draft, runner, baseRevision: overwrite ? 0 : base, deploy: true });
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
      toast({ title: "Couldn't deploy", description: errorText(e), tone: "danger" });
    }
  };

  const discard = async () => {
    if (!(await confirm({ title: "Discard your edits?", body: "The editor goes back to the deployed code. This can't be undone.", confirmLabel: "Discard", danger: true }))) return;
    setDraft(fn.spec);
    setBase(fn.revision);
    setRunner(undefined);
    drafts.delete(fn.id);
  };

  // Drag the editor's bottom edge to resize it (for this session).
  const drag = useRef<{ y: number; h: number } | null>(null);
  const onGrip = (e: PointerEvent<HTMLDivElement>) => {
    drag.current = { y: e.clientY, h: height };
    e.currentTarget.setPointerCapture(e.pointerId);
  };
  const onGripMove = (e: PointerEvent<HTMLDivElement>) => {
    if (drag.current) setHeight(Math.max(160, Math.min(1600, drag.current.h + e.clientY - drag.current.y)));
  };

  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- tab-wide ⌘S deploys; the Deploy button is the pointer and keyboard path
    <div
      className="flex flex-col gap-3"
      onKeyDown={(e) => {
        if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === "s") {
          e.preventDefault();
          if (dirty) void deploy();
        }
      }}
    >
      <div className="flex h-8 items-center gap-2">
        <RunnerSelect runners={runners} value={runnerId} onChange={(id) => setRunner(id === fn.runner ? undefined : id)} />
        <DeployState fn={fn} busy={busy} />
        <span className="flex-1" />
        <IconButton label="Discard edits" icon={Undo2} size="icon-sm" disabled={!dirty} onClick={discard} />
        <Tip content={dirty ? "Save as a revision and deploy" : "Nothing to deploy: edit the code or a trigger first"} shortcut={dirty ? ["mod", "s"] : undefined}>
          <Button variant="primary" size="sm" icon={Upload} disabled={!dirty} onClick={() => deploy()}>
            Deploy
          </Button>
        </Tip>
      </div>
      {fn.runnerError && <p className="rounded-md bg-warning/10 px-3 py-2 text-xs text-warning">{fn.runnerError}</p>}
      {runnerView && !runnerView.available && runnerView.unavailableReason && (
        <p className="rounded-md bg-warning/10 px-3 py-2 text-xs text-warning">{runnerView.unavailableReason}</p>
      )}

      {draft.image && !files.length ? (
        <Field label="Image" htmlFor="k-fn-image" hint="It serves HTTP on $PORT (8080 unless set). Kild calls it for every trigger.">
          <Input id="k-fn-image" mono value={draft.image} onChange={(e) => setDraft({ ...draft, image: e.target.value })} />
        </Field>
      ) : (
        <section className="overflow-hidden rounded-[12px] bg-surface shadow-[0_0_0_1px_var(--color-line)]" aria-label="Code">
          <FileStrip
            spec={draft}
            current={current?.path}
            onPick={setFile}
            onChange={(s, pick) => {
              setDraft(s);
              if (pick) setFile(pick);
            }}
          />
          <div style={{ height }} className="relative">
            <Suspense fallback={<Skeleton className="absolute inset-2 rounded-md" />}>
              {current && (
                <CodeEditor className="h-full" path={current.path} value={current.content} onChange={(v) => setDraft((d) => setContent(d, current.path, v))} onSave={() => dirty && void deploy()} />
              )}
            </Suspense>
          </div>
          {/* Pointer-only grip; the keyboard path is the ui.functions.editor.height setting. */}
          <div
            aria-hidden
            onPointerDown={onGrip}
            onPointerMove={onGripMove}
            onPointerUp={() => (drag.current = null)}
            className="h-1.5 cursor-row-resize bg-transparent transition-colors hover:bg-tint/[0.06]"
          />
          <CheckBar check={shownCheck} dirty={dirty} fn={fn} />
        </section>
      )}

      <Tabs value={sub} onChange={setSub} items={subs} aria-label="Function tools" />
      {sub === "test" && <TestPanel fn={fn} spec={draft} dirty={dirty} state={test} setState={setTest} />}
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
      {sub === "config" && <ConfigPanel envId={envId} fn={fn} spec={draft} setSpec={setDraft} runner={runnerView} />}
    </div>
  );
}

function RunnerSelect({ runners, value, onChange }: { runners: FunctionRunnerView[] | undefined; value: string | undefined; onChange(id: string): void }) {
  const items = (runners ?? []).map((r) => ({
    value: r.id,
    label: r.name,
    description: `${r.component} · ${r.tier === "isolate" ? "runs your code in its own runtime" : "builds a container"}${r.error ? ` · ${r.error}` : ""}`,
    badge: r.error ? "down" : !r.available ? "not installed" : r.isDefault ? "default" : undefined,
    badgeTone: r.error || !r.available ? ("warn" as const) : ("neutral" as const),
  }));
  return <Select aria-label="Runner" className="w-56" value={value} onChange={onChange} items={items} placeholder={runners ? "No runner set up" : "Loading runners…"} />;
}

function DeployState({ fn, busy }: { fn: FunctionView; busy: boolean }) {
  const d = fn.latest;
  if (!d) return <span className="text-xs text-fg-subtle">Not deployed yet</span>;
  const failed = d.state === "failed" || d.state === "crashed";
  return (
    <button
      type="button"
      onClick={() => openDeployment(fn.id, d.id)}
      className={cn("k-ring flex h-7 items-center gap-1.5 rounded-sm px-2 text-xs transition-colors hover:bg-tint/[0.05]", failed ? "text-danger" : busy ? "text-building" : "text-fg-muted")}
    >
      {busy ? <SpinnerClassic size={12} /> : failed ? <CircleAlert size={13} aria-hidden /> : <CircleCheck size={13} aria-hidden className="text-live" />}
      <span className="tabular">
        {busy ? `Deploying revision ${d.revision}…` : failed ? `Revision ${d.revision} failed` : `Revision ${fn.serving?.revision ?? d.revision} serving`}
      </span>
    </button>
  );
}

function CheckBar({ check, dirty, fn }: { check: Check; dirty: boolean; fn: FunctionView }) {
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
            : check.state === "done"
              ? "No problems found"
              : "Edited";
  const tone = errs.length || check.error ? "text-danger" : warns.length ? "text-warning" : "text-fg-subtle";
  return (
    <div className="flex h-7 items-center gap-2 border-t border-line px-3 text-2xs">
      <span className="grid size-3 place-items-center" aria-hidden>
        {check.state === "checking" ? <SpinnerFill size={11} /> : errs.length ? <CircleAlert size={12} className="text-danger" /> : <Braces size={12} className="text-fg-faint" />}
      </span>
      <Tip content={all.length > 1 ? all.join("\n") : undefined}>
        <span className={cn("min-w-0 flex-1 truncate", tone)}>{text}</span>
      </Tip>
      {all.length > 1 && <span className="shrink-0 text-fg-subtle tabular">{all.length} problems</span>}
    </div>
  );
}

function FileStrip({ spec, current, onPick, onChange }: { spec: Spec; current: string | undefined; onPick(p: string): void; onChange(s: Spec, pick?: string): void }) {
  const files = spec.files ?? [];
  const [renaming, setRenaming] = useState<string | null>(null);
  const [name, setName] = useState("");
  const err = renaming !== null ? pathError(name, files, renaming || undefined) : undefined;

  const add = () => {
    const p = freshName(files, spec.entry);
    onChange({ ...spec, files: [...files, { path: p, content: "" }], entry: spec.entry || p }, p);
    setRenaming(p);
    setName(p);
  };
  const commit = () => {
    if (err && name.trim() !== renaming) toast({ title: "Kept the old name", description: err, tone: "info" });
    if (renaming && !err && name.trim() !== renaming) onChange(renameFile(spec, renaming, name.trim()), name.trim());
    setRenaming(null);
  };
  const remove = async (p: string) => {
    if (files.length <= 1) return toast({ title: "A function needs at least one file", description: "Add another file first, then delete this one.", tone: "info" });
    if (!(await confirm({ title: `Delete ${p}?`, body: "It is removed from the function with your next deploy.", confirmLabel: "Delete", danger: true }))) return;
    const next = removeFile(spec, p);
    onChange(next, next.files?.[0]?.path);
  };
  const menu = (p: string): MenuEntry[] => [
    { kind: "item", label: "Rename", icon: FileCode2, onSelect: () => (setRenaming(p), setName(p)) },
    { kind: "item", label: "Make it the entry file", icon: Star, disabled: spec.entry === p ? "It is the entry file" : false, onSelect: () => onChange({ ...spec, entry: p }) },
    { kind: "item", label: "Copy contents", icon: Braces, onSelect: () => void copyText(files.find((f) => f.path === p)?.content ?? "", p) },
    { kind: "separator" },
    { kind: "item", label: "Delete", icon: Trash2, danger: true, onSelect: () => void remove(p) },
  ];

  return (
    <div className="flex h-9 items-center gap-0.5 overflow-x-auto border-b border-line px-1.5" role="tablist" aria-label="Files">
      {files.map((f) =>
        renaming === f.path ? (
            <input
              key={f.path}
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
              className={cn("k-ring h-6 w-36 rounded-xs bg-surface-2 px-2 font-mono text-[11px] text-fg outline-none", err && "shadow-[0_0_0_1px_var(--color-danger)]")}
            />
        ) : (
          <FileChip key={f.path} path={f.path} entry={spec.entry === f.path} active={current === f.path} onPick={() => onPick(f.path)} onRename={() => (setRenaming(f.path), setName(f.path))} menu={() => menu(f.path)} />
        ),
      )}
      <IconButton label="New file" icon={FilePlus2} size="icon-sm" onClick={add} />
    </div>
  );
}

function FileChip({ path, entry, active, onPick, onRename, menu }: { path: string; entry: boolean; active: boolean; onPick(): void; onRename(): void; menu: () => MenuEntry[] }) {
  const onContextMenu = useContextMenu(menu);
  return (
    <button
      type="button"
      role="tab"
      aria-selected={active}
      onClick={onPick}
      onDoubleClick={onRename}
      onContextMenu={onContextMenu}
      className={cn(
        "k-ring flex h-6 shrink-0 items-center gap-1.5 rounded-xs px-2 font-mono text-[11px] transition-[background-color,color,scale] duration-[calc(140ms*var(--k-dur,1))] active:scale-[0.97]",
        active ? "bg-surface-3 text-fg" : "text-fg-muted hover:bg-tint/[0.05] hover:text-fg",
      )}
    >
      {entry && <Star size={10} aria-label="entry file" className="fill-current text-accent" />}
      {path}
    </button>
  );
}
