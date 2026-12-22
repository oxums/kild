// A resource's backups, newest first, grouped by day like Time Machine's
// timeline: a state dot, the time, what made it, tier chips, the restore-test
// badge, a pin star and the size in mono. A row opens in place for details
// (checksum, key, destination, errors in what/why/fix) and its actions; the ⋯
// button and right-click give the same menu. New rows spring in at the top.
import { ArchiveRestore, ChevronRight, Download, FileText, MoreHorizontal, ShieldCheck, Star, Trash2 } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useRef, useState } from "react";
import { cn } from "@/lib/cn";
import { bytes, duration } from "@/lib/format";
import { useSpring } from "@/lib/motion";
import { Button, IconButton } from "@/ui/button";
import { openContextMenu, useContextMenu } from "@/ui/context-menu";
import { EmptyState } from "@/ui/empty-state";
import { Skeleton } from "@/ui/skeleton";
import { SpinnerClassic } from "@/ui/spinners";
import { Tip } from "@/ui/tooltip";
import { backupTone, groupByDay, inFlight, METHOD_LABEL, tierChips, toneText, TRIGGER_LABEL, testRunning, type Subject } from "./logic";
import { backupRowMenu } from "./menus";
import * as ops from "./ops";
import { ProblemCard, RestoreTestBadge, StateDot, TierChips } from "./parts";
import { useDestinations, useTimeline } from "./queries";
import { openRestoreOf, openRunLogs } from "./store";
import type { Backup } from "./types";
import { History } from "lucide-react";

const time = new Intl.DateTimeFormat(undefined, { hour: "2-digit", minute: "2-digit", hourCycle: "h23" });

export function Timeline({ subject, focus }: { subject: Subject; focus?: string }) {
  const q = useTimeline(subject.envId, subject.resourceId);
  const [open, setOpen] = useState<string | null>(focus ?? null);
  const items = q.data?.pages.flatMap((p) => p.items) ?? [];
  const groups = groupByDay(items);
  const more = useRef<HTMLDivElement>(null);
  const { hasNextPage, isFetchingNextPage, fetchNextPage } = q;

  // Scrolling to the end loads the next page.
  useEffect(() => {
    const el = more.current;
    if (!el || !hasNextPage) return;
    const io = new IntersectionObserver((e) => e[0]?.isIntersecting && !isFetchingNextPage && void fetchNextPage(), { rootMargin: "200px" });
    io.observe(el);
    return () => io.disconnect();
  }, [hasNextPage, isFetchingNextPage, fetchNextPage]);

  // A new focus (a toast's Show, a failure link) opens that row.
  const [seen, setSeen] = useState(focus);
  if (focus !== seen) {
    setSeen(focus);
    if (focus) setOpen(focus);
  }

  if (q.isPending)
    return (
      <div className="flex flex-col gap-1 pt-2" aria-busy>
        {Array.from({ length: 6 }, (_, i) => (
          <div key={i} className="flex h-11 items-center gap-3 px-2">
            <Skeleton className="size-2 rounded-full" />
            <Skeleton className="h-4 w-12" />
            <Skeleton className="h-4 flex-1" />
            <Skeleton className="h-4 w-14" />
          </div>
        ))}
      </div>
    );
  if (q.isError) return <ProblemCard className="mt-3" problem={{ code: "load", what: "Couldn't load the backups", why: q.error.message, fix: "Check the connection, then press Retry." }} actions={<Button size="sm" onClick={() => q.refetch()}>Retry</Button>} />;
  if (!items.length)
    return (
      <EmptyState
        icon={History}
        title={`No backups of ${subject.name} yet`}
        body="Back up now to make the first one, or turn on a schedule in Policy. Backups are encrypted with this instance's master key."
        action={
          <Button variant="primary" onClick={() => ops.backUpNow(subject)}>
            Back up now
          </Button>
        }
      />
    );

  return (
    <div className="flex flex-col pb-4">
      {groups.map((g) => (
        <section key={g.key} aria-label={g.label}>
          <h3 className="sticky top-0 z-10 bg-surface/90 px-2 pt-3 pb-1 text-2xs font-medium text-fg-subtle backdrop-blur">{g.label}</h3>
          <ul className="flex flex-col">
            <AnimatePresence initial={false}>
              {g.items.map((b) => (
                <Row key={b.id} b={b} open={open === b.id} onToggle={() => setOpen((o) => (o === b.id ? null : b.id))} subject={subject} />
              ))}
            </AnimatePresence>
          </ul>
        </section>
      ))}
      <div ref={more} className="flex h-10 items-center justify-center text-2xs text-fg-subtle">
        {isFetchingNextPage ? <SpinnerClassic size={14} /> : hasNextPage ? <Button size="xs" variant="ghost" onClick={() => fetchNextPage()}>Load older</Button> : items.length > 8 ? "That's every backup" : ""}
      </div>
    </div>
  );
}

function Row({ b, open, onToggle, subject }: { b: Backup; open: boolean; onToggle(): void; subject: Subject }) {
  const spring = useSpring("bouncy");
  const snappy = useSpring("snappy");
  const menu = useContextMenu(() => backupRowMenu(b));
  const tone = backupTone[b.state];
  const running = inFlight(b);
  const dests = useDestinations().data;
  const dest = dests?.find((d) => d.id === b.destinationId);
  const label = b.note || (b.method === "base" ? METHOD_LABEL.base! : TRIGGER_LABEL[b.trigger]);
  return (
    <motion.li
      layout="position"
      initial={{ opacity: 0, y: -8, scale: 0.98 }}
      animate={{ opacity: 1, y: 0, scale: 1 }}
      exit={{ opacity: 0, scale: 0.98 }}
      transition={spring}
      onContextMenu={menu}
      className={cn("rounded-md transition-colors duration-150", open ? "bg-surface-2 shadow-[0_0_0_1px_var(--color-line)]" : "hover:bg-tint/[0.03]")}
    >
      <div className="group flex h-11 items-center gap-2.5 px-2">
        <button type="button" onClick={onToggle} aria-expanded={open} className="k-ring flex min-w-0 flex-1 items-center gap-2.5 rounded-sm text-left">
          <ChevronRight size={12} className={cn("shrink-0 text-fg-faint transition-transform duration-200 ease-out", open && "rotate-90")} aria-hidden />
          <StateDot tone={tone} />
          <span className="w-10 shrink-0 font-mono text-xs text-fg tabular">{time.format(new Date(b.createdAt))}</span>
          <span className={cn("min-w-0 flex-1 truncate text-[13px]", b.note ? "text-fg" : "text-fg-muted")} title={label}>
            {running ? <span className={toneText[tone]}>{b.state === "queued" ? "Queued…" : "Backing up…"}</span> : b.state === "failed" ? <span className="text-crashed">{b.error?.what ?? "Failed"}</span> : label}
          </span>
          <TierChips tiers={tierChips(b.tiers)} />
          <RestoreTestBadge test={b.restoreTest} />
          <span className="w-14 shrink-0 text-right font-mono text-xs text-fg-muted tabular">{b.state === "succeeded" ? bytes(b.storedBytes) : running ? "" : "—"}</span>
        </button>
        <Tip content={b.pinned ? "Pinned: kept until unpinned" : "Pin: keep forever"}>
          <button
            type="button"
            aria-pressed={b.pinned}
            aria-label={b.pinned ? "Unpin" : "Pin"}
            disabled={b.id.startsWith("tmp_")}
            onClick={() => ops.pinBackup(b)}
            className={cn(
              "k-ring grid size-6 shrink-0 place-items-center rounded-full transition-[color,opacity,scale] duration-150 active:scale-90",
              b.pinned ? "text-warning" : "text-fg-faint opacity-0 group-hover:opacity-100 focus-visible:opacity-100 hover:text-fg",
            )}
          >
            <motion.span key={String(b.pinned)} initial={{ scale: 0.6, rotate: -30 }} animate={{ scale: 1, rotate: 0 }} transition={spring} className="grid">
              <Star size={13} fill={b.pinned ? "currentColor" : "none"} />
            </motion.span>
          </button>
        </Tip>
        <IconButton label="More" size="icon-sm" icon={MoreHorizontal} onClick={(e) => openContextMenu({ clientX: e.clientX, clientY: e.clientY, currentTarget: e.currentTarget }, backupRowMenu(b))} />
      </div>
      <AnimatePresence initial={false}>
        {open && (
          <motion.div initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={snappy} className="overflow-hidden">
            <div className="flex flex-col gap-3 px-3 pt-1 pb-3">
              {b.error && <ProblemCard problem={b.error} />}
              <dl className="grid grid-cols-[auto_1fr] gap-x-4 gap-y-1 text-xs">
                <Meta k="Kind" v={`${METHOD_LABEL[b.method] ?? b.method}${b.engine ? ` · ${b.engine}` : ""} · ${TRIGGER_LABEL[b.trigger]}`} />
                <Meta k="Size" v={b.state === "succeeded" ? `${bytes(b.storedBytes)} stored · ${bytes(b.sizeBytes)} before compression` : "—"} mono />
                <Meta k="Took" v={b.durationMs ? duration(b.durationMs) : running ? "running…" : "—"} mono />
                <Meta k="Where" v={dest ? `${dest.name} (${dest.kind})` : b.destinationId || "—"} />
                <Meta k="Key" v={b.keyId || "—"} mono />
                <Meta k="sha256" v={b.sha256 || "—"} mono copy={b.sha256} />
                <Meta k="Id" v={b.id} mono copy={b.id} />
              </dl>
              <div className="flex flex-wrap gap-1.5">
                <Button size="sm" variant="primary" icon={ArchiveRestore} disabled={b.state !== "succeeded"} onClick={() => openRestoreOf(b, subject)}>
                  Restore…
                </Button>
                <Button size="sm" icon={Download} disabled={b.state !== "succeeded"} onClick={() => ops.downloadBackup(b)}>
                  Download
                </Button>
                <Button size="sm" icon={ShieldCheck} disabled={b.state !== "succeeded" || testRunning(b.restoreTest)} onClick={() => ops.verifyBackup(b)}>
                  Verify now
                </Button>
                <Button size="sm" icon={FileText} disabled={b.id.startsWith("tmp_")} onClick={() => openRunLogs(b.id, `${b.resourceName} backup`)}>
                  Logs
                </Button>
                <span className="flex-1" />
                <IconButton label={b.pinned ? "Pinned: unpin to delete" : "Delete…"} size="icon-sm" icon={Trash2} disabled={b.pinned || running} onClick={() => ops.deleteBackup(b)} />
              </div>
            </div>
          </motion.div>
        )}
      </AnimatePresence>
    </motion.li>
  );
}

function Meta({ k, v, mono, copy }: { k: string; v: string; mono?: boolean; copy?: string }) {
  return (
    <>
      <dt className="text-fg-subtle">{k}</dt>
      <dd className={cn("min-w-0 truncate text-fg-muted", mono && "font-mono text-[11px] tabular")}>
        {copy ? (
          <button type="button" className="k-ring max-w-full truncate rounded-[3px] text-left hover:text-fg" title={`Copy ${k}`} onClick={() => ops.copy(copy, k)}>
            {v}
          </button>
        ) : (
          v
        )}
      </dd>
    </>
  );
}
