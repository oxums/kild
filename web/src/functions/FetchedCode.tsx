// The Code tab of a function whose code comes from a repository, a build or a
// registry (D121): the files or the component the serving deployment fetched,
// read-only, with where they came from ("from <repo>@<sha>: <path>"). Edit a
// copy turns the function back to Manual with these files in the editor (a
// component: Upload instead, which keeps this one until you replace it); Source
// settings and Fetch again are beside it, and every action is also in the
// context menu. A registry shows its digest beside the tag, as each deployment
// keeps the one it pulled (Spin's and wasmCloud's lock files pin the same way,
// https://spinframework.dev/distributing-apps).
import { Braces, Copy, Download, ExternalLink, FileCode2, FileUp, GitBranch, Package, PencilLine, RotateCw, Settings2, Star } from "lucide-react";
import { lazy, Suspense, useState } from "react";
import { api } from "@/api/api";
import { mentionItem } from "@/assistant/mention-menu";
import { cn } from "@/lib/cn";
import { ago, bytes } from "@/lib/format";
import { copyText } from "@/panel/CopyButton";
import { copy, errorText } from "@/panel/ops";
import { getPanel, openDeployment } from "@/panel/panel-store";
import { Button, IconButton } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { EmptyState } from "@/ui/empty-state";
import type { MenuEntry } from "@/ui/menu-types";
import { Skeleton } from "@/ui/skeleton";
import { SpinnerClassic } from "@/ui/spinners";
import { toast } from "@/ui/toast";
import { Tip } from "@/ui/tooltip";
import type { FnFile, FunctionCode, FunctionView, Spec } from "./api";
import { ComponentRow, downloadComponent } from "./ArtifactCard";
import { BinaryFile, downloadFnFile } from "./BinaryFile";
import { useContents, withFile } from "./code";
import { BUSY_STATES, fileSize, isBinary, isRef, originLabel, originText, sourceKind } from "./logic";

const CodeEditor = lazy(() => import("./CodeEditor"));

export function FetchedCode({ fn, spec, component, height, onEditCopy, onManual }: { fn: FunctionView; spec: Spec; component: boolean; height: number; onEditCopy(code: FunctionCode | undefined): void; onManual(): void }) {
  const code = fn.code;
  const artifact = code?.artifact;
  const wasm = code ? !!artifact : component; // what is shown: the last deployment may have run the other kind
  const SourceIcon = sourceKind(spec.source) === "oci" ? Package : GitBranch;
  // The source was only just picked here: nothing can be fetched again before a deploy saves it.
  const unsaved = sourceKind(fn.spec.source) === "manual";
  // Shown read-only below, so its contents are loaded here and not with the function (D455).
  const [read, setRead] = useState<{ of?: string; files: FnFile[] }>({ files: [] });
  const files = (read.of === code?.deploymentId && read.files.length ? read.files : code?.files) ?? [];
  const contents = useContents(fn.id, files, (f) => setRead({ of: code?.deploymentId, files: f(files) }), ["function"]);
  const [file, setFile] = useState(code?.entry ?? "");
  const current = files.find((f) => f.path === file) ?? files.find((f) => f.path === code?.entry) ?? files[0];
  const busy = !!fn.latest && BUSY_STATES.has(fn.latest.state);
  const failed = fn.latest?.state === "failed" && fn.latest.id !== code?.deploymentId;
  const again = () => api.redeploy(fn.id).then(() => undefined, (e) => toast({ title: "Couldn't fetch again", description: errorText(e), tone: "danger" }));
  const settings = () => getPanel()?.setTab("settings");
  const cantFetch = busy ? "A deployment is running" : unsaved ? "Deploy first: the source is not saved yet" : false;
  const canCopy = component || !!files.length;
  const copyLabel = component ? "Upload instead" : "Edit a copy";
  const CopyIcon = component ? FileUp : PencilLine;
  const menu = (): MenuEntry[] => [
    ...(canCopy ? [{ kind: "item" as const, label: copyLabel, icon: CopyIcon, onSelect: () => onEditCopy(code) }] : []),
    { kind: "item", label: "Fetch again and deploy", icon: RotateCw, disabled: cantFetch, onSelect: () => void again() },
    ...(artifact && code
      ? [
          { kind: "item" as const, label: "Download", icon: Download, onSelect: () => void downloadComponent(fn, artifact, code.deploymentId) },
          { kind: "item" as const, label: "Copy digest", icon: Copy, onSelect: () => void copy(artifact.digest, "digest") },
        ]
      : []),
    { kind: "item", label: "Source settings", icon: Settings2, onSelect: settings },
    ...(code
      ? [
          { kind: "item" as const, label: "Open the deployment", icon: ExternalLink, onSelect: () => openDeployment(fn.id, code.deploymentId, "build") },
          { kind: "item" as const, label: "Copy where it came from", icon: Copy, onSelect: () => void copy(originText(code.origin), "source") },
        ]
      : []),
    // A component's function keeps none behind its source.
    ...(component ? [] : [{ kind: "separator" as const }, { kind: "item" as const, label: "Back to the previous manual code", icon: FileCode2, onSelect: onManual }]),
  ];
  const onContextMenu = useContextMenu(menu);
  const waitIcon = busy ? <SpinnerClassic size={18} /> : <SourceIcon size={18} aria-hidden />;
  const waitText = busy
    ? "The deployment is fetching the code: it shows here when it runs."
    : unsaved && spec.source?.ref
      ? `Deploy to pull ${spec.source.ref} and move the function to it.`
      : `No deployment has fetched the code yet. Deploy to fetch it from the ${SourceIcon === Package ? "registry" : "repository"}.`;
  const fetchButton = !cantFetch && (
    <Button size="sm" variant="primary" icon={RotateCw} onClick={again}>
      Fetch and deploy
    </Button>
  );

  return (
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- the context menu repeats the bar's buttons
    <section onContextMenu={onContextMenu} className="overflow-hidden rounded-[12px] bg-surface shadow-[0_0_0_1px_var(--color-line)]" aria-label="Fetched code (read-only)">
      <div className="flex h-9 items-center gap-2 border-b border-line pr-1.5 pl-3 text-xs">
        <SourceIcon size={13} aria-hidden className="shrink-0 text-fg-subtle" />
        <span className="min-w-0 flex-1 truncate text-fg-muted" title={code ? originText(code.origin) : undefined}>
          {code ? (
            <>
              from <span className="font-mono text-[11px] text-fg">{originLabel(code.origin)}</span>
              <span className="text-fg-subtle"> · read-only</span>
            </>
          ) : busy ? (
            "Fetching the code…"
          ) : (
            "Not fetched yet"
          )}
        </span>
        <Tip content="Fetch again and deploy">
          <IconButton label="Fetch again" icon={RotateCw} size="icon-sm" disabled={!!cantFetch} onClick={again} />
        </Tip>
        <IconButton label="Source settings" icon={Settings2} size="icon-sm" onClick={settings} />
        <Button size="sm" variant="secondary" icon={CopyIcon} disabled={!canCopy} onClick={() => onEditCopy(code)}>
          {copyLabel}
        </Button>
      </div>
      {wasm ? (
        // One row, as high before the first fetch as after it.
        <div className="flex min-h-20 items-center">
          {artifact && code ? (
            <>
              <div className="min-w-0 flex-1">
                <ComponentRow artifact={artifact} from={`fetched ${ago(code.origin.fetchedAt)}`} />
              </div>
              <IconButton label="Download" icon={Download} className="mr-3" onClick={() => downloadComponent(fn, artifact, code.deploymentId)} />
            </>
          ) : (
            <div className="flex flex-1 items-center gap-3 px-3 py-2 text-xs text-fg-subtle">
              <span className="grid size-10 shrink-0 place-items-center">{waitIcon}</span>
              <p className="min-w-0 flex-1 text-pretty break-words">{waitText}</p>
              {fetchButton}
            </div>
          )}
        </div>
      ) : (
        <>
          <div className="flex h-9 items-center gap-0.5 overflow-x-auto border-b border-line px-1.5" role="tablist" aria-label="Files">
            {files.map((f) => (
              <Chip key={f.path} id={fn.id} f={f} agent={() => mentionItem({ kind: "file", id: f.path, name: f.path, environmentId: fn.environmentId, resourceId: fn.id, resource: fn.name })} entry={code?.entry === f.path} active={current?.path === f.path} onPick={() => setFile(f.path)} />
            ))}
          </div>
          <div style={{ height }} className="relative">
            {contents.error ? (
              <EmptyState
                icon={FileCode2}
                title="Couldn't load the code"
                body={errorText(contents.error)}
                action={
                  <Button size="sm" onClick={() => contents.refetch()}>
                    Try again
                  </Button>
                }
              />
            ) : current && isRef(current) ? (
              <Skeleton className="absolute inset-2 rounded-md" />
            ) : current && isBinary(current) ? (
              <BinaryFile id={fn.id} file={current} />
            ) : current ? (
              <Suspense fallback={<Skeleton className="absolute inset-2 rounded-md" />}>
                <CodeEditor className="h-full" path={current.path} value={current.content} readOnly onChange={() => {}} onSave={() => {}} />
              </Suspense>
            ) : (
              <div className="absolute inset-0 grid place-items-center p-6 text-center text-xs text-fg-subtle">
                <div className="flex max-w-sm flex-col items-center gap-2">
                  {waitIcon}
                  <p>{waitText}</p>
                  {fetchButton}
                </div>
              </div>
            )}
          </div>
        </>
      )}
      <div className={cn("flex h-7 items-center gap-2 border-t border-line px-3 text-2xs", failed ? "text-danger" : "text-fg-subtle")}>
        <Braces size={12} aria-hidden className="shrink-0 text-fg-faint" />
        <span className="min-w-0 flex-1 truncate" title={failed ? fn.latest?.message : undefined}>
          {failed
            ? `The last fetch failed: ${fn.latest?.message ?? "see its build log"}`
            : component
              ? SourceIcon === Package
                ? "Push a new one and fetch again, or Upload instead to replace it here."
                : "Push a new one to the repository (it redeploys), or Upload instead to replace it here."
              : "Edit it in the repository (pushes redeploy), or Edit a copy to change it here."}
        </span>
      </div>
    </section>
  );
}

function Chip({ id, f, agent, entry, active, onPick }: { id: string; f: FnFile; agent: () => MenuEntry; entry: boolean; active: boolean; onPick(): void }) {
  const onContextMenu = useContextMenu(() => [
    isBinary(f) ? { kind: "item", label: "Download", icon: Download, onSelect: () => void withFile(id, f, downloadFnFile) } : { kind: "item", label: "Copy contents", icon: Braces, onSelect: () => void withFile(id, f, (x) => copyText(x.content, f.path)) },
    agent(),
  ]);
  return (
    <button
      type="button"
      role="tab"
      aria-selected={active}
      onClick={onPick}
      onContextMenu={(e) => {
        e.stopPropagation();
        onContextMenu(e);
      }}
      className={cn(
        "k-ring flex h-6 shrink-0 items-center gap-1.5 rounded-xs px-2 font-mono text-[11px] transition-[background-color,color,scale] duration-[calc(140ms*var(--k-dur,1))] active:scale-[0.97]",
        active ? "bg-surface-3 text-fg" : "text-fg-muted hover:bg-tint/[0.05] hover:text-fg",
      )}
    >
      {entry && <Star size={10} aria-label="entry file" className="fill-current text-accent" />}
      {f.path}
      {isBinary(f) && <span className="text-fg-subtle tabular">{bytes(fileSize(f), 1)}</span>}
    </button>
  );
}
