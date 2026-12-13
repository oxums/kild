// Opens one file: a preview (image, PDF, video, audio) or a text editor. The
// editor is a monospace textarea with a line-number gutter (no heavy editor
// dependency); ⌘/Ctrl+S saves with the file's modified time, so a write by
// someone else in between comes back as a conflict (412) instead of being
// overwritten: Reload loads theirs and keeps yours one click away, Overwrite
// saves yours anyway. ← → step through the folder's previewable files.
import { AlertTriangle, ChevronLeft, ChevronRight, Download, FileQuestion, RotateCcw, Save } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useRef, useState, type KeyboardEvent } from "react";
import { cn } from "@/lib/cn";
import { ago, bytes } from "@/lib/format";
import { useSpring } from "@/lib/motion";
import { errorText } from "@/panel/ops";
import { Button, IconButton } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { Dialog } from "@/ui/dialog";
import { Kbd } from "@/ui/kbd";
import { SpinnerScan } from "@/ui/spinners";
import { toast } from "@/ui/toast";
import { files } from "./api";
import { cannotEdit, cannotOpen, previewKind, saveText } from "./logic";
import { download, writeRisk, type Ctx } from "./ops";
import type { FileEntry } from "./types";
import { recent, refreshFiles } from "./uploads";

type Load = { state: "loading" } | { state: "error"; message: string } | { state: "url"; url: string } | { state: "text"; text: string; modifiedMs: number };

export function Viewer({ ctx, entry, list, onAt, onClose }: { ctx: Ctx; entry: FileEntry | null; list: FileEntry[]; onAt(e: FileEntry): void; onClose(): void }) {
  // Keep the last file rendered while the dialog animates out.
  const [last, setLast] = useState(entry);
  if (entry && entry !== last) setLast(entry);
  const shown = entry ?? last;
  const [dirty, setDirty] = useState(false);
  const close = async () => {
    if (dirty && !(await confirm({ title: "Discard your changes?", body: `${shown?.name} has edits that aren't saved. Closing throws them away.`, confirmLabel: "Discard", danger: true }))) return;
    setDirty(false);
    onClose();
  };
  const openable = list.filter((e) => !e.isDir && !cannotOpen(e, ctx.target ?? { maxPreviewBytes: Infinity }));
  const i = shown ? openable.findIndex((e) => e.path === shown.path) : -1;
  const go = (d: 1 | -1) => {
    const next = openable[i + d];
    if (next && !dirty) onAt(next);
  };
  return (
    <Dialog
      open={!!entry}
      onOpenChange={(o) => !o && void close()}
      size="lg"
      className="w-[min(960px,calc(100vw-32px))]"
      title={
        <span className="flex min-w-0 items-center gap-2">
          <span className="truncate font-mono text-[15px]">{shown?.name}</span>
          <span className={cn("size-1.5 shrink-0 rounded-full bg-staged transition-[opacity,scale] duration-200", dirty ? "scale-100 opacity-100" : "scale-50 opacity-0")} aria-label={dirty ? "Unsaved changes" : undefined} />
        </span>
      }
      description={shown ? <span className="font-mono text-2xs tabular">{shown.path} · {bytes(shown.size, 1)} · {shown.modeText} · changed {ago(shown.modifiedMs)}</span> : undefined}
    >
      {shown && <Body key={shown.path} ctx={ctx} entry={shown} onDirty={setDirty} onStep={go} canStep={{ prev: i > 0 && !dirty, next: i >= 0 && i < openable.length - 1 && !dirty }} />}
    </Dialog>
  );
}

function Body({ ctx, entry, onDirty, onStep, canStep }: { ctx: Ctx; entry: FileEntry; onDirty(d: boolean): void; onStep(d: 1 | -1): void; canStep: { prev: boolean; next: boolean } }) {
  const kind = previewKind(entry.name);
  const blocked = cannotOpen(entry, ctx.target ?? { maxPreviewBytes: Infinity });
  const [load, setLoad] = useState<Load>({ state: "loading" });

  useEffect(() => {
    if (blocked) return;
    let alive = true;
    let url = "";
    const p = kind === "text" ? files.readText(ctx.id, entry.path, ctx.replica).then((t) => ({ state: "text" as const, ...t })) : files.inlineUrl(ctx.id, entry.path, ctx.replica).then((u) => ((url = u), { state: "url" as const, url: u }));
    p.then(
      (l) => alive && setLoad(l),
      (e) => alive && setLoad({ state: "error", message: errorText(e) }),
    );
    return () => {
      alive = false;
      if (url.startsWith("blob:")) URL.revokeObjectURL(url);
    };
  }, [ctx.id, ctx.replica, entry.path, kind, blocked]);

  const nav = (
    <div className="flex items-center gap-1">
      <IconButton label="Previous file" shortcut={["arrowleft"]} icon={ChevronLeft} size="icon-sm" disabled={!canStep.prev} onClick={() => onStep(-1)} />
      <IconButton label="Next file" shortcut={["arrowright"]} icon={ChevronRight} size="icon-sm" disabled={!canStep.next} onClick={() => onStep(1)} />
    </div>
  );
  const stepKeys = (e: KeyboardEvent) => {
    if ((e.target as HTMLElement).closest("textarea, input")) return;
    if (e.key === "ArrowLeft") onStep(-1);
    if (e.key === "ArrowRight") onStep(1);
  };

  if (blocked)
    return (
      <div className="flex flex-col items-center gap-3 py-10 text-center">
        <FileQuestion size={22} className="text-fg-subtle" />
        <p className="max-w-96 text-pretty text-fg-muted">{blocked}</p>
        {!entry.special && (
          <Button icon={Download} onClick={() => download(ctx, entry)}>
            Download
          </Button>
        )}
      </div>
    );
  if (load.state === "loading")
    return (
      <div className="grid h-[60vh] place-items-center text-fg-subtle" aria-busy aria-label="Loading the file">
        <SpinnerScan size={18} />
      </div>
    );
  if (load.state === "error")
    return (
      <div className="flex h-[60vh] flex-col items-center justify-center gap-3 text-center">
        <AlertTriangle size={20} className="text-danger" />
        <p className="max-w-96 text-pretty text-fg-muted">{load.message}</p>
        <Button icon={Download} onClick={() => download(ctx, entry)}>
          Download instead
        </Button>
      </div>
    );
  if (load.state === "text") return <Editor ctx={ctx} entry={entry} initial={load.text} modifiedMs={load.modifiedMs} onDirty={onDirty} nav={nav} />;
  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- ← → step between files while the preview has focus
    <div className="flex flex-col gap-2" onKeyDown={stepKeys}>
      <div className="grid h-[62vh] place-items-center overflow-hidden rounded-md bg-canvas shadow-[0_0_0_1px_var(--color-line)]">
        {kind === "image" && <img src={load.url} alt={entry.name} className="k-rise max-h-full max-w-full object-contain [image-rendering:auto]" />}
        {kind === "pdf" && <object data={load.url} type="application/pdf" aria-label={entry.name} className="size-full bg-white" />}
        {kind === "video" && (
          // oxlint-disable-next-line jsx-a11y/media-has-caption -- user files carry no caption track
          <video src={load.url} controls className="max-h-full max-w-full" />
        )}
        {kind === "audio" && (
          // oxlint-disable-next-line jsx-a11y/media-has-caption -- user files carry no caption track
          <audio src={load.url} controls className="w-[min(420px,90%)]" />
        )}
      </div>
      <div className="flex items-center justify-between">
        {nav}
        <Button size="sm" icon={Download} onClick={() => download(ctx, entry)}>
          Download
        </Button>
      </div>
    </div>
  );
}

function Editor({ ctx, entry, initial, modifiedMs, onDirty, nav }: { ctx: Ctx; entry: FileEntry; initial: string; modifiedMs: number; onDirty(d: boolean): void; nav: React.ReactNode }) {
  const spring = useSpring("bouncy");
  const t = ctx.target;
  const readOnlyWhy = t ? cannotEdit({ ...entry, size: Math.max(entry.size, new Blob([initial]).size) }, t) : undefined;
  const [text, setText] = useState(initial);
  const [base, setBase] = useState({ text: initial, modifiedMs });
  const [conflict, setConflict] = useState(false);
  const [mine, setMine] = useState<string | null>(null);
  const [saving, setSaving] = useState(false);
  const area = useRef<HTMLTextAreaElement>(null);
  const gutter = useRef<HTMLDivElement>(null);
  const dirty = text !== base.text;
  useEffect(() => onDirty(dirty), [dirty, onDirty]);
  useEffect(() => () => onDirty(false), [onDirty]);

  const lines = Math.max(1, text.split("\n").length);
  const tooBig = t ? new Blob([text]).size > t.maxEditBytes : false;

  const save = async (force = false) => {
    if (readOnlyWhy || saving || (!dirty && !force)) return;
    if (tooBig) return void toast({ tone: "danger", title: "Too large to save here", description: "The text passed files.max_edit_bytes. Shorten it, or download, edit and upload the file." });
    setSaving(true);
    try {
      const r = await saveText((body, o) => files.put(ctx.id, entry.path, body, o, ctx.replica), text, base.modifiedMs, force);
      if (r.kind === "conflict") return setConflict(true);
      setBase({ text, modifiedMs: r.entry.modifiedMs });
      setConflict(false);
      setMine(null);
      recent.set(entry.path, Date.now());
      void refreshFiles(ctx.id);
      toast({ tone: "success", title: `Saved ${entry.name}`, duration: 1600 });
    } catch (e) {
      toast({ tone: "danger", title: `Couldn't save ${entry.name}`, description: `${errorText(e)} Your edits are still in the editor.` });
    } finally {
      setSaving(false);
    }
  };

  const reload = async () => {
    try {
      const theirs = await files.readText(ctx.id, entry.path, ctx.replica);
      setMine(text);
      setBase(theirs);
      setText(theirs.text);
      setConflict(false);
    } catch (e) {
      toast({ tone: "danger", title: "Couldn't reload", description: errorText(e) });
    }
  };

  const onKey = (e: KeyboardEvent<HTMLTextAreaElement>) => {
    if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === "s") {
      e.preventDefault();
      void save();
    } else if (e.key === "Tab" && !e.shiftKey && !readOnlyWhy) {
      // Tab indents (two spaces) instead of leaving the editor; Esc then Tab still moves focus.
      e.preventDefault();
      const el = e.currentTarget;
      el.setRangeText("  ", el.selectionStart, el.selectionEnd, "end");
      setText(el.value);
    }
  };

  const risk = writeRisk(t, entry.path, entry.persistent).trim();

  return (
    <div className="flex flex-col gap-2">
      <AnimatePresence initial={false}>
        {conflict && (
          <motion.div key="conflict" initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="overflow-hidden">
            <div className="flex items-center gap-3 rounded-md bg-warning/10 px-3 py-2 text-xs text-fg shadow-[inset_0_0_0_1px_color-mix(in_oklab,var(--color-warning)_35%,transparent)]">
              <AlertTriangle size={14} className="shrink-0 text-warning" />
              <span className="min-w-0 flex-1 text-pretty">Someone else changed {entry.name} after you opened it. Reload loads their version (yours stays one click away), or overwrite theirs with yours.</span>
              <Button size="xs" variant="ghost" onClick={reload}>
                Reload
              </Button>
              <Button size="xs" variant="danger" onClick={() => save(true)}>
                Overwrite
              </Button>
            </div>
          </motion.div>
        )}
        {mine !== null && !conflict && (
          <motion.div key="mine" initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="overflow-hidden">
            <div className="flex items-center gap-3 rounded-md bg-surface-2 px-3 py-2 text-xs text-fg-muted">
              <span className="min-w-0 flex-1">Showing their version. Your edits are kept.</span>
              <Button size="xs" variant="ghost" icon={RotateCcw} onClick={() => (setText(mine), setMine(null))}>
                Restore my edits
              </Button>
            </div>
          </motion.div>
        )}
      </AnimatePresence>
      <div className="relative flex h-[60vh] overflow-hidden rounded-md bg-canvas font-mono text-xs leading-5 shadow-[0_0_0_1px_var(--color-line)]">
        <div ref={gutter} aria-hidden className="w-12 shrink-0 overflow-hidden border-r border-line py-2 pr-2 text-right text-fg-faint tabular select-none">
          {Array.from({ length: lines }, (_, n) => (
            <div key={n}>{n + 1}</div>
          ))}
        </div>
        <textarea
          ref={area}
          aria-label={`Contents of ${entry.name}`}
          value={text}
          readOnly={!!readOnlyWhy}
          spellCheck={false}
          autoCapitalize="off"
          autoComplete="off"
          wrap="off"
          onChange={(e) => setText(e.target.value)}
          onKeyDown={onKey}
          onScroll={(e) => gutter.current && (gutter.current.scrollTop = e.currentTarget.scrollTop)}
          className="k-no-ring min-w-0 flex-1 resize-none bg-transparent px-3 py-2 text-fg outline-none [scrollbar-width:thin] [tab-size:2]"
        />
      </div>
      <div className="flex h-8 items-center justify-between gap-3">
        {nav}
        <span className="min-w-0 flex-1 truncate text-2xs text-fg-subtle" title={readOnlyWhy ?? risk}>
          {readOnlyWhy ? `Read-only: ${readOnlyWhy}` : risk || <>Save with <Kbd keys={["mod", "s"]} /> · Tab indents</>}
        </span>
        <span className="shrink-0 font-mono text-2xs text-fg-subtle tabular">{lines} lines</span>
        {!readOnlyWhy && (
          <Button size="sm" variant="primary" icon={Save} disabled={!dirty || tooBig} onClick={() => save()}>
            Save
          </Button>
        )}
      </div>
    </div>
  );
}
