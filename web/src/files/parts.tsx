// Small pieces of the file browser: the permissions dialog (octal and a
// read/write/execute grid kept in sync, like Cyberduck's and Finder's Get
// Info), the upload tray, banners and badges.
import { Check, ChevronDown, RotateCw, X, type LucideIcon } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useState, type ReactNode } from "react";
import { cn } from "@/lib/cn";
import { bytes } from "@/lib/format";
import { useSpring } from "@/lib/motion";
import { Button, IconButton } from "@/ui/button";
import { Dialog } from "@/ui/dialog";
import { Field, Input } from "@/ui/input";
import { SpinnerFill } from "@/ui/spinners";
import { totals, useQueue, type UploadItem } from "@/buckets/uploads";
import type { UploadQueue } from "@/buckets/uploads";
import { octal, parseOctal, rwx } from "./logic";
import type { FileEntry } from "./types";

// ---- permissions ----

const WHO = [
  ["Owner", 6],
  ["Group", 3],
  ["Others", 0],
] as const;
const WHAT = [
  ["Read", 4],
  ["Write", 2],
  ["Execute", 1],
] as const;

export function ChmodDialog({ entry, onSubmit, onClose }: { entry: FileEntry | null; onSubmit(e: FileEntry, mode: number): Promise<string | undefined>; onClose(): void }) {
  const [last, setLast] = useState(entry);
  if (entry && entry !== last) setLast(entry);
  const shown = entry ?? last;
  const [mode, setMode] = useState(0);
  const [text, setText] = useState("");
  const [error, setError] = useState<string>();
  const [was, setWas] = useState<FileEntry | null>(null);
  if (entry !== was) {
    setWas(entry);
    if (entry) {
      setMode(entry.mode & 0o7777);
      setText(octal(entry.mode));
      setError(undefined);
    }
  }
  const set = (m: number) => {
    setMode(m);
    setText(octal(m));
    setError(undefined);
  };
  const submit = async () => {
    const m = parseOctal(text);
    if (m === null) return setError("Type 3 or 4 octal digits, like 644 or 0755.");
    const err = shown && (await onSubmit(shown, m));
    if (err) setError(err);
    else onClose();
  };
  return (
    <Dialog
      open={!!entry}
      onOpenChange={(o) => !o && onClose()}
      title="Permissions"
      description={shown ? <span className="font-mono">{shown.path}</span> : undefined}
      size="sm"
      footer={
        <>
          <Button variant="ghost" onClick={onClose}>
            Cancel
          </Button>
          <Button variant="primary" onClick={submit}>
            Apply
          </Button>
        </>
      }
    >
      <form
        className="flex flex-col gap-3"
        onSubmit={(e) => {
          e.preventDefault();
          void submit();
        }}
      >
        <div className="grid grid-cols-[64px_repeat(3,1fr)] items-center gap-y-1 text-xs">
          <span />
          {WHAT.map(([w]) => (
            <span key={w} className="text-center text-2xs text-fg-subtle">
              {w}
            </span>
          ))}
          {WHO.map(([who, sh]) => (
            <Row key={who} label={who}>
              {WHAT.map(([w, bit]) => {
                const on = !!(mode & (bit << sh));
                return (
                  <label key={w} className="grid h-8 cursor-default place-items-center">
                    <input type="checkbox" className="peer sr-only" checked={on} onChange={() => set(mode ^ (bit << sh))} aria-label={`${who} ${w.toLowerCase()}`} />
                    <span className="k-ring grid size-5 place-items-center rounded-[5px] bg-surface-3 shadow-[inset_0_0_0_1px_var(--color-line)] transition-[background-color,scale] duration-150 ease-out peer-checked:bg-accent peer-focus-visible:ring-2 peer-focus-visible:ring-accent active:scale-90">
                      <Check size={12} strokeWidth={3} className={cn("text-on-accent transition-[opacity,scale] duration-200 ease-[cubic-bezier(0.34,1.5,0.64,1)]", on ? "scale-100 opacity-100" : "scale-50 opacity-0")} />
                    </span>
                  </label>
                );
              })}
            </Row>
          ))}
        </div>
        <Field label="Octal" htmlFor="k-fs-mode" error={error} hint={<span className="font-mono">{rwx(parseOctal(text) ?? mode)}</span>}>
          <Input
            id="k-fs-mode"
            mono
            value={text}
            autoComplete="off"
            spellCheck={false}
            aria-invalid={!!error}
            onChange={(e) => {
              setText(e.target.value);
              const m = parseOctal(e.target.value);
              if (m !== null) setMode(m);
              setError(undefined);
            }}
          />
        </Field>
      </form>
    </Dialog>
  );
}

function Row({ label, children }: { label: string; children: ReactNode }) {
  return (
    <>
      <span className="text-fg-muted">{label}</span>
      {children}
    </>
  );
}

// ---- banners and badges ----

export function Banner({ icon: Icon, tone, children }: { icon: LucideIcon; tone: "warn" | "info" | "danger"; children: ReactNode }) {
  const cls = { warn: "bg-warning/8 text-warning", info: "bg-accent/8 text-accent", danger: "bg-danger/8 text-danger" }[tone];
  return (
    <div className={cn("flex items-start gap-2 rounded-md px-2.5 py-1.5 text-2xs leading-4", cls)}>
      <Icon size={13} aria-hidden className="mt-px shrink-0" />
      <span className="min-w-0 text-pretty text-fg-muted">{children}</span>
    </div>
  );
}

export function Badge({ children, tone = "neutral", title }: { children: string; tone?: "neutral" | "live" | "accent" | "warn"; title?: string }) {
  const cls = { neutral: "bg-tint/[0.06] text-fg-muted", live: "bg-live/12 text-live", accent: "bg-accent/12 text-accent", warn: "bg-warning/12 text-warning" }[tone];
  return (
    <span title={title} className={cn("shrink-0 rounded-full px-1.5 font-mono text-[10px] leading-4", cls)}>
      {children}
    </span>
  );
}

// ---- upload tray (the bucket browser's, for a file target's queue) ----

export const TRAY_H = 52;

function Bar({ value, tone }: { value: number; tone: string }) {
  const spring = useSpring("gentle");
  return (
    <div className="h-1 overflow-hidden rounded-full bg-surface-3">
      <motion.div className={`h-full w-full origin-left rounded-full ${tone}`} initial={false} animate={{ scaleX: Math.max(0, Math.min(1, value)) }} transition={spring} />
    </div>
  );
}

/** Children after `ms`: the fill spinner shows only for waits over 300 ms (CLAUDE.md). */
function Later({ ms, children }: { ms: number; children: ReactNode }) {
  const [on, setOn] = useState(false);
  useEffect(() => {
    const t = setTimeout(() => setOn(true), ms);
    return () => clearTimeout(t);
  }, [ms]);
  return on ? children : null;
}

function TrayRow({ it, onCancel, onRetry }: { it: UploadItem; onCancel(): void; onRetry(): void }) {
  const p = it.size ? it.sent / it.size : it.state === "done" ? 1 : 0;
  return (
    <div className="flex h-10 items-center gap-2.5 px-3">
      <span className="grid size-4 shrink-0 place-items-center text-fg-subtle">
        {it.state === "done" ? (
          <Check size={13} className="text-live" />
        ) : it.state === "uploading" ? (
          <Later ms={300}>
            <SpinnerFill size={12} />
          </Later>
        ) : it.state === "failed" ? (
          <X size={13} className="text-danger" />
        ) : null}
      </span>
      <div className="min-w-0 flex-1">
        <div className="flex items-baseline justify-between gap-2 text-xs">
          <span className="truncate font-mono text-fg" title={it.key}>
            {it.name}
          </span>
          <span className="shrink-0 font-mono text-2xs text-fg-subtle tabular">
            {it.state === "failed" ? "failed" : it.state === "cancelled" ? "cancelled" : it.state === "queued" ? "waiting" : `${bytes(it.state === "done" ? it.size : it.sent, 1)}/${bytes(it.size, 1)}`}
          </span>
        </div>
        {it.state === "failed" ? (
          <div className="truncate text-2xs text-danger" title={it.error}>
            {it.error}
          </div>
        ) : (
          <div className="mt-1">
            <Bar value={p} tone={it.state === "done" ? "bg-live" : it.state === "cancelled" ? "bg-fg-faint" : "bg-accent"} />
          </div>
        )}
      </div>
      {(it.state === "uploading" || it.state === "queued") && <IconButton label="Cancel upload" icon={X} size="icon-sm" onClick={onCancel} />}
      {(it.state === "failed" || it.state === "cancelled") && <IconButton label="Retry (resumes)" icon={RotateCw} size="icon-sm" onClick={onRetry} />}
    </div>
  );
}

export function UploadTray({ queue }: { queue: UploadQueue }) {
  const items = useQueue(queue);
  const [open, setOpen] = useState(false);
  const spring = useSpring("bouncy");
  const t = totals(items);
  const pct = t.bytes ? t.sent / t.bytes : t.files && t.done === t.files ? 1 : 0;
  const busy = t.active > 0;
  const summary = busy ? `Uploading ${Math.min(t.done + 1, t.files)} of ${t.files} · ${Math.floor(pct * 100)}%` : t.failed ? `${t.failed} failed · ${t.done} uploaded` : `Uploaded ${t.done} ${t.done === 1 ? "file" : "files"}`;
  return (
    <AnimatePresence>
      {items.length > 0 && (
        <motion.section
          key="tray"
          initial={{ opacity: 0, y: 16, scale: 0.98 }}
          animate={{ opacity: 1, y: 0, scale: 1 }}
          exit={{ opacity: 0, y: 16, transition: { duration: 0.15 } }}
          transition={spring}
          className="absolute inset-x-0 bottom-0 z-10 overflow-hidden rounded-lg bg-overlay shadow-float backdrop-blur-xl"
          aria-label="Uploads"
        >
          <AnimatePresence initial={false}>
            {open && (
              <motion.div key="rows" initial={{ height: 0 }} animate={{ height: "auto" }} exit={{ height: 0 }} transition={spring} className="overflow-hidden border-b border-line">
                <div className="max-h-56 overflow-y-auto py-1 [scrollbar-width:thin]">
                  {items.map((it) => (
                    <TrayRow key={it.id} it={it} onCancel={() => queue.cancel(it.id)} onRetry={() => queue.retry(it.id)} />
                  ))}
                </div>
              </motion.div>
            )}
          </AnimatePresence>
          <div className="flex items-center gap-2 px-3" style={{ height: TRAY_H }}>
            <button type="button" className="k-ring min-w-0 flex-1 rounded-xs text-left outline-none" onClick={() => setOpen((o) => !o)} aria-expanded={open}>
              <div className="flex items-baseline justify-between gap-2 text-xs">
                <span className={t.failed && !busy ? "truncate text-danger" : "truncate text-fg"} aria-live="polite">
                  {summary}
                </span>
                <span className="shrink-0 font-mono text-2xs text-fg-subtle tabular">
                  {bytes(t.sent, 1)}/{bytes(t.bytes, 1)}
                </span>
              </div>
              <div className="mt-1.5">
                <Bar value={pct} tone={t.failed && !busy ? "bg-danger" : busy ? "bg-accent" : "bg-live"} />
              </div>
            </button>
            {t.failed > 0 && <IconButton label="Retry failed" icon={RotateCw} size="icon-sm" onClick={() => queue.retryFailed()} />}
            {busy ? <IconButton label="Cancel all uploads" icon={X} size="icon-sm" onClick={() => queue.cancelAll()} /> : <IconButton label="Clear finished uploads" icon={X} size="icon-sm" onClick={() => queue.clearFinished()} />}
            <IconButton label={open ? "Hide files" : "Show files"} icon={ChevronDown} size="icon-sm" className={open ? "" : "[&_svg]:rotate-180"} onClick={() => setOpen((o) => !o)} />
          </div>
        </motion.section>
      )}
    </AnimatePresence>
  );
}
