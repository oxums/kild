// The upload tray, like Dropbox's and Google Drive's: a one-line summary with
// a byte-weighted progress bar that expands into per-file rows (progress,
// cancel, retry). It floats over the bottom of the list, so opening or
// closing it never moves the rows.
import { Check, ChevronDown, RotateCw, X } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useState } from "react";
import { bytes } from "@/lib/format";
import { useSpring } from "@/lib/motion";
import { IconButton } from "@/ui/button";
import { SpinnerFill } from "@/ui/spinners";
import { count } from "../logic";
import { totals, useQueue, type UploadItem } from "../uploads";
import { queueFor } from "./upload";

/** The collapsed tray's height: the list leaves this much room at its end. */
export const TRAY_H = 52;

function Bar({ value, tone = "bg-accent" }: { value: number; tone?: string }) {
  const spring = useSpring("gentle");
  return (
    <div className="h-1 overflow-hidden rounded-full bg-surface-3">
      <motion.div className={`h-full w-full origin-left rounded-full ${tone}`} initial={false} animate={{ scaleX: Math.max(0, Math.min(1, value)) }} transition={spring} />
    </div>
  );
}

/** Children after `ms` (the fill spinner only shows for waits longer than 300 ms, per CLAUDE.md). */
function Later({ ms, children }: { ms: number; children: React.ReactNode }) {
  const [on, setOn] = useState(false);
  useEffect(() => {
    const t = setTimeout(() => setOn(true), ms);
    return () => clearTimeout(t);
  }, [ms]);
  return on ? children : null;
}

function Row({ it, onCancel, onRetry }: { it: UploadItem; onCancel(): void; onRetry(): void }) {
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
      {(it.state === "failed" || it.state === "cancelled") && <IconButton label="Retry" icon={RotateCw} size="icon-sm" onClick={onRetry} />}
    </div>
  );
}

export function UploadTray({ envId, bucketId }: { envId: string; bucketId: string }) {
  const q = queueFor(envId, bucketId);
  const items = useQueue(q);
  const [open, setOpen] = useState(false);
  const spring = useSpring("bouncy");
  const t = totals(items);
  const pct = t.bytes ? t.sent / t.bytes : t.files && t.done === t.files ? 1 : 0;
  const busy = t.active > 0;
  const summary = busy
    ? `Uploading ${count(t.done + 1 > t.files ? t.files : t.done + 1)} of ${count(t.files)} · ${Math.floor(pct * 100)}%`
    : t.failed
      ? `${count(t.failed)} failed · ${count(t.done)} uploaded`
      : `Uploaded ${count(t.done)} ${t.done === 1 ? "file" : "files"}`;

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
                    <Row key={it.id} it={it} onCancel={() => q.cancel(it.id)} onRetry={() => q.retry(it.id)} />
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
            {t.failed > 0 && <IconButton label="Retry failed" icon={RotateCw} size="icon-sm" onClick={() => q.retryFailed()} />}
            {busy ? (
              <IconButton label="Cancel all uploads" icon={X} size="icon-sm" onClick={() => q.cancelAll()} />
            ) : (
              <IconButton label="Clear finished uploads" icon={X} size="icon-sm" onClick={() => q.clearFinished()} />
            )}
            <IconButton label={open ? "Hide files" : "Show files"} icon={ChevronDown} size="icon-sm" className={open ? "" : "[&_svg]:rotate-180"} onClick={() => setOpen((o) => !o)} />
          </div>
        </motion.section>
      )}
    </AnimatePresence>
  );
}
