// The Code tab of a function whose code comes from a repository or a build
// (D121): the files the serving deployment fetched, read-only, with where
// they came from ("from <repo>@<sha>: <path>"). Edit a copy turns the
// function back to Manual with these files in the editor; Source settings
// and Fetch again are beside it, and every action is also in the context menu.
import { Braces, Copy, Download, ExternalLink, FileCode2, GitBranch, PencilLine, RotateCw, Settings2, Star } from "lucide-react";
import { lazy, Suspense, useState } from "react";
import { api } from "@/api/api";
import { cn } from "@/lib/cn";
import { bytes } from "@/lib/format";
import { copyText } from "@/panel/CopyButton";
import { copy, errorText } from "@/panel/ops";
import { getPanel, openDeployment } from "@/panel/panel-store";
import { Button, IconButton } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import type { MenuEntry } from "@/ui/menu-types";
import { Skeleton } from "@/ui/skeleton";
import { SpinnerClassic } from "@/ui/spinners";
import { toast } from "@/ui/toast";
import { Tip } from "@/ui/tooltip";
import type { FnFile, FunctionView } from "./api";
import { BinaryFile, downloadFnFile } from "./BinaryFile";
import { BUSY_STATES, fileSize, isBinary, originLabel } from "./logic";

const CodeEditor = lazy(() => import("./CodeEditor"));

export function FetchedCode({ fn, height, onEditCopy, onManual }: { fn: FunctionView; height: number; onEditCopy(files: FnFile[], entry: string): void; onManual(): void }) {
  const code = fn.code;
  const files = code?.files ?? [];
  const [file, setFile] = useState(code?.entry ?? "");
  const current = files.find((f) => f.path === file) ?? files.find((f) => f.path === code?.entry) ?? files[0];
  const busy = !!fn.latest && BUSY_STATES.has(fn.latest.state);
  const failed = fn.latest?.state === "failed" && fn.latest.id !== code?.deploymentId;
  const again = () => api.redeploy(fn.id).then(() => undefined, (e) => toast({ title: "Couldn't fetch again", description: errorText(e), tone: "danger" }));
  const settings = () => getPanel()?.setTab("settings");
  const menu = (): MenuEntry[] => [
    ...(code ? [{ kind: "item" as const, label: "Edit a copy", icon: PencilLine, onSelect: () => onEditCopy(files, code.entry) }] : []),
    { kind: "item", label: "Fetch again and deploy", icon: RotateCw, disabled: busy ? "A deployment is running" : false, onSelect: () => void again() },
    { kind: "item", label: "Source settings", icon: Settings2, onSelect: settings },
    ...(code
      ? [
          { kind: "item" as const, label: "Open the deployment", icon: ExternalLink, onSelect: () => openDeployment(fn.id, code.deploymentId, "build") },
          { kind: "item" as const, label: "Copy where it came from", icon: Copy, onSelect: () => void copy(originLabel(code.origin), "source") },
        ]
      : []),
    { kind: "separator" },
    { kind: "item", label: "Back to the previous manual code", icon: FileCode2, onSelect: onManual },
  ];
  const onContextMenu = useContextMenu(menu);

  return (
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- the context menu repeats the bar's buttons
    <section onContextMenu={onContextMenu} className="overflow-hidden rounded-[12px] bg-surface shadow-[0_0_0_1px_var(--color-line)]" aria-label="Fetched code (read-only)">
      <div className="flex h-9 items-center gap-2 border-b border-line pr-1.5 pl-3 text-xs">
        <GitBranch size={13} aria-hidden className="shrink-0 text-fg-subtle" />
        <span className="min-w-0 flex-1 truncate text-fg-muted">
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
          <IconButton label="Fetch again" icon={RotateCw} size="icon-sm" disabled={busy} onClick={again} />
        </Tip>
        <IconButton label="Source settings" icon={Settings2} size="icon-sm" onClick={settings} />
        <Button size="sm" variant="secondary" icon={PencilLine} disabled={!code} onClick={() => code && onEditCopy(files, code.entry)}>
          Edit a copy
        </Button>
      </div>
      <div className="flex h-9 items-center gap-0.5 overflow-x-auto border-b border-line px-1.5" role="tablist" aria-label="Files">
        {files.map((f) => (
          <Chip key={f.path} f={f} entry={code?.entry === f.path} active={current?.path === f.path} onPick={() => setFile(f.path)} />
        ))}
      </div>
      <div style={{ height }} className="relative">
        {current && isBinary(current) ? (
          <BinaryFile file={current} />
        ) : current ? (
          <Suspense fallback={<Skeleton className="absolute inset-2 rounded-md" />}>
            <CodeEditor className="h-full" path={current.path} value={current.content} readOnly onChange={() => {}} onSave={() => {}} />
          </Suspense>
        ) : (
          <div className="absolute inset-0 grid place-items-center p-6 text-center text-xs text-fg-subtle">
            <div className="flex max-w-sm flex-col items-center gap-2">
              {busy ? <SpinnerClassic size={18} /> : <GitBranch size={18} aria-hidden />}
              <p>{busy ? "The deployment is fetching the code: it shows here when it runs." : "No deployment has fetched the code yet. Deploy to fetch it from the repository."}</p>
              {!busy && (
                <Button size="sm" variant="primary" icon={RotateCw} onClick={again}>
                  Fetch and deploy
                </Button>
              )}
            </div>
          </div>
        )}
      </div>
      <div className={cn("flex h-7 items-center gap-2 border-t border-line px-3 text-2xs", failed ? "text-danger" : "text-fg-subtle")}>
        <Braces size={12} aria-hidden className="shrink-0 text-fg-faint" />
        <span className="min-w-0 flex-1 truncate" title={failed ? fn.latest?.message : undefined}>
          {failed ? `The last fetch failed: ${fn.latest?.message ?? "see its build log"}` : "Edit it in the repository (pushes redeploy), or Edit a copy to change it here."}
        </span>
      </div>
    </section>
  );
}

function Chip({ f, entry, active, onPick }: { f: FnFile; entry: boolean; active: boolean; onPick(): void }) {
  const onContextMenu = useContextMenu(() => [
    isBinary(f) ? { kind: "item", label: "Download", icon: Download, onSelect: () => downloadFnFile(f) } : { kind: "item", label: "Copy contents", icon: Braces, onSelect: () => void copyText(f.content, f.path) },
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
