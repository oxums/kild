// Right-sizing on the Metrics page (D214): one line per suggestion ("api:
// memory limit 1gb → 512mb, peak 310mb in 7 days"), a small chart of the
// window with the limit and the suggestion drawn as lines, Stage change and a
// menu (also on right-click: Apply…, Why?, Dismiss, Copy). Why? unfolds the
// reasoning in place. Nothing applies by itself: Apply stages the edit in
// your draft after a confirmation that shows it, then Review opens.
import { useQueryClient } from "@tanstack/react-query";
import { AlertTriangle, ChevronDown, Cpu, Gauge, Layers, MemoryStick, MoonStar, MoreHorizontal, RefreshCw, Skull } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useRef, useState, type MouseEvent, type ReactNode } from "react";
import { ApiError } from "@/api/api";
import { Problem } from "@/data/parts";
import { openReview } from "@/envs/review";
import { cn } from "@/lib/cn";
import { ago } from "@/lib/format";
import { useReduce, useSpring } from "@/lib/motion";
import { Button } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { openContextMenu } from "@/ui/context-menu";
import { Skeleton } from "@/ui/skeleton";
import { toast } from "@/ui/toast";
import { Tip } from "@/ui/tooltip";
import { insightApi, insightKey, useSuggestions, type InsightSuggestion, type SuggestionList } from "./api";
import { changeText, copyText, dimLabel, evidenceText, sortSuggestions, sparkPath, sparkY, suggestionMenu } from "./logic";

const dimIcon = { memory: MemoryStick, cpu: Cpu, replicas: Layers, sleep: MoonStar } as const;
const CHART_W = 96;
const CHART_H = 24;

/** Apply: confirm with the change in full, stage it, offer Review. Shared by the row, its menu and the card chip. */
export async function applySuggestion(sg: InsightSuggestion, envId: string, refresh: () => void) {
  const c = changeText(sg);
  const ok = await confirm({
    title: `Stage ${dimLabel(sg).toLowerCase()} for ${sg.name}?`,
    body: (
      <div className="flex flex-col gap-2 text-[13px]">
        <div className="font-mono tabular-nums">
          {c.from} → {c.to}
          {c.tag ? ` (${c.tag})` : ""}
        </div>
        <div className="text-fg-muted">It goes into your draft like any edit: nothing changes until you deploy it from Review.</div>
        {(sg.warnings ?? []).map((w) => (
          <div key={w} className="flex gap-1.5 text-warning">
            <AlertTriangle size={14} className="mt-0.5 shrink-0" />
            {w}
          </div>
        ))}
        {sg.quota && <div className="text-danger">{sg.quota}</div>}
      </div>
    ),
    confirmLabel: "Stage change",
  });
  if (!ok) return;
  await toast.promise(insightApi.stage(sg.id), {
    loading: `Staging ${sg.name}…`,
    success: () => ({ title: `Staged: ${sg.name} ${dimLabel(sg).toLowerCase()} ${c.to}`, action: { label: "Review", onClick: () => openReview(envId) } }),
    error: `Couldn't stage ${sg.name}'s ${dimLabel(sg).toLowerCase()}`,
  }).catch(() => undefined); // the toast shows what, why and the fix
  refresh();
}

/** Dismiss with Undo (the toast's countdown, ⌘Z). */
export async function dismissSuggestion(sg: InsightSuggestion, body: { forGood?: boolean; days?: number }, refresh: () => void) {
  await toast.promise(insightApi.dismiss(sg.id, body), {
    loading: "Dismissing…",
    success: () => ({
      title: body.forGood ? `Dismissed for good: ${sg.name}` : `Dismissed for ${body.days} days: ${sg.name}`,
      description: sg.dimension === "memory" ? "An out-of-memory kill brings a raise back anyway." : undefined,
      undo: () => insightApi.undismiss(sg.id).then(refresh),
    }),
    error: "Couldn't dismiss it",
  }).catch(() => undefined);
  refresh();
}

function copy(text: string, what: string) {
  void navigator.clipboard.writeText(text).then(
    () => toast({ title: `Copied ${what}`, tone: "success" }),
    () => toast({ title: "Couldn't copy", description: "The browser refused the clipboard. Allow it for this site, or select the text by hand.", tone: "danger" }),
  );
}

function MiniChart({ sg }: { sg: InsightSuggestion }) {
  const pts = sg.evidence.chart ?? [];
  if (pts.length < 2) return <span aria-hidden className="inline-block shrink-0" style={{ width: CHART_W, height: CHART_H }} />;
  const top = Math.max(sg.current, sg.suggested);
  const yCur = sg.current > 0 ? sparkY(sg.current, pts, CHART_H, top) : undefined;
  const ySug = sparkY(sg.suggested, pts, CHART_H, top);
  return (
    <svg width={CHART_W} height={CHART_H} className="shrink-0 overflow-visible" role="img" aria-label={`Use over the window against the ${dimLabel(sg).toLowerCase()}`}>
      {yCur !== undefined && <line x1={0} x2={CHART_W} y1={yCur} y2={yCur} className="stroke-fg-subtle" strokeWidth={1} strokeDasharray="2 2" />}
      <line x1={0} x2={CHART_W} y1={ySug} y2={ySug} className={sg.direction === "lower" ? "stroke-success" : "stroke-warning"} strokeWidth={1} strokeDasharray="3 2" />
      <path d={sparkPath(pts, CHART_W, CHART_H, top)} fill="none" className="stroke-accent" strokeWidth={1.25} strokeLinejoin="round" />
    </svg>
  );
}

function Row({ sg, envId, list, refresh, open, onToggle }: { sg: InsightSuggestion; envId: string; list: SuggestionList; refresh: () => void; open: boolean; onToggle: () => void }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const Icon = sg.oom ? Skull : (dimIcon[sg.dimension as keyof typeof dimIcon] ?? Gauge);
  const c = changeText(sg);
  const days = Math.round(list.windowMs / 86_400_000);
  const menu = () =>
    suggestionMenu(
      sg,
      list.dismissDays,
      {
        apply: () => void applySuggestion(sg, envId, refresh),
        dismiss: (d) => void dismissSuggestion(sg, { days: d ?? list.dismissDays }, refresh),
        dismissForGood: () => void dismissSuggestion(sg, { forGood: true }, refresh),
        why: () => !open && onToggle(),
        copy: () => copy(copyText(sg), "the suggestion"),
        copyId: () => copy(sg.id, "the id"),
      },
      true,
    );
  const onMenu = (e: MouseEvent) => openContextMenu(e, menu);
  return (
    <motion.li layout={!reduce} transition={spring} className="rounded-md" onContextMenu={onMenu}>
      <div className="group flex h-12 items-center gap-3 rounded-md px-2.5 hover:bg-tint/[0.04]">
        <span className={cn("grid size-7 shrink-0 place-items-center rounded-sm", sg.oom ? "bg-danger/10 text-danger" : "bg-tint/[0.05] text-fg-muted")}>
          <Icon size={15} strokeWidth={1.8} />
        </span>
        <button type="button" onClick={onToggle} aria-expanded={open} className="flex min-w-0 flex-1 flex-col items-start text-left">
          <span className="flex w-full min-w-0 items-center gap-1.5 text-[13px]">
            <span className="truncate font-medium text-fg">{sg.name}</span>
            <span className="shrink-0 text-fg-muted">{dimLabel(sg).toLowerCase()}</span>
            <span className="shrink-0 font-mono text-xs tabular-nums text-fg">
              {c.from} → {c.to}
            </span>
            {c.tag && <span className="shrink-0 rounded-xs bg-accent/10 px-1 text-2xs text-accent">{c.tag}</span>}
            {sg.staged && <span className="shrink-0 rounded-xs bg-building/10 px-1 text-2xs text-building">staged</span>}
          </span>
          <span className="flex w-full min-w-0 items-center gap-1.5 text-xs text-fg-muted">
            <span className="truncate">{evidenceText(sg, days)}</span>
            {sg.confidence !== "high" && <span className="shrink-0 text-fg-subtle">· {sg.confidence} confidence</span>}
          </span>
        </button>
        {(sg.quota || (sg.warnings?.length ?? 0) > 0) && (
          <Tip content={sg.quota ?? sg.warnings?.[0]}>
            <AlertTriangle size={14} className={cn("shrink-0", sg.quota ? "text-danger" : "text-warning")} aria-label={sg.quota ?? sg.warnings?.[0]} />
          </Tip>
        )}
        <MiniChart sg={sg} />
        <Button size="xs" variant="secondary" onClick={() => applySuggestion(sg, envId, refresh)}>
          {sg.staged ? "Stage again" : "Stage change"}
        </Button>
        <button
          type="button"
          aria-label={`More for ${sg.name}`}
          className="grid size-6 shrink-0 place-items-center rounded-xs text-fg-muted transition-transform hover:bg-tint/[0.06] active:scale-90"
          onClick={(e) => openContextMenu(e, menu)}
        >
          <MoreHorizontal size={15} />
        </button>
      </div>
      <AnimatePresence initial={false}>
        {open && (
          <motion.div
            key="why"
            initial={reduce ? false : { height: 0, opacity: 0 }}
            animate={{ height: "auto", opacity: 1 }}
            exit={{ height: 0, opacity: 0 }}
            transition={spring}
            className="overflow-hidden"
          >
            <ul className="ml-12 flex flex-col gap-1 pr-3 pb-3 text-xs text-fg-muted">
              {(sg.why ?? []).map((w) => (
                <li key={w} className="text-pretty">
                  {w}
                </li>
              ))}
              {(sg.warnings ?? []).map((w) => (
                <li key={w} className="text-pretty text-warning">
                  {w}
                </li>
              ))}
              {sg.quota && <li className="text-pretty text-danger">{sg.quota}</li>}
              <li className="text-fg-subtle tabular-nums">
                {Math.round(sg.evidence.coverage * 100)}% of the window has metrics · {sg.evidence.days.toFixed(1)} days
              </li>
            </ul>
          </motion.div>
        )}
      </AnimatePresence>
    </motion.li>
  );
}

function Disclosure({ label, children }: { label: string; children: ReactNode }) {
  const [open, setOpen] = useState(false);
  const spring = useSpring("snappy");
  return (
    <div className="text-xs">
      <button type="button" onClick={() => setOpen(!open)} aria-expanded={open} className="flex items-center gap-1 text-fg-muted hover:text-fg">
        <motion.span animate={{ rotate: open ? 0 : -90 }} transition={spring} className="inline-flex">
          <ChevronDown size={13} />
        </motion.span>
        {label}
      </button>
      <AnimatePresence initial={false}>
        {open && (
          <motion.div key="body" initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="overflow-hidden">
            <div className="flex flex-col gap-1 pt-1.5 pl-4">{children}</div>
          </motion.div>
        )}
      </AnimatePresence>
    </div>
  );
}

/** The section: list, notes and dismissed ones. focus: a resource whose rows open first (from the card chip). */
export function SizingSection({ envId, focus }: { envId: string; focus?: string }) {
  const qc = useQueryClient();
  const q = useSuggestions(envId);
  const [open, setOpen] = useState<string | undefined>(() => (focus ? `${envId}~${focus}~` : undefined));
  const refresh = () => void qc.invalidateQueries({ queryKey: insightKey.env(envId) });
  const recompute = async () => {
    const fresh = await insightApi.list(envId, true);
    qc.setQueryData(insightKey.env(envId), fresh);
  };
  const list = q.data;
  const rows = list ? sortSuggestions(list.suggestions ?? []) : [];
  const ref = useRef<HTMLElement>(null);
  const focused = !!focus && !!list;
  useEffect(() => {
    if (focused) ref.current?.scrollIntoView({ block: "start", behavior: "smooth" });
  }, [focused]);
  // Turned off for this project (features.insight): the section is not there at all.
  if (q.error instanceof ApiError && q.error.code === "feature_off") return null;
  return (
    <section ref={ref} className="flex scroll-mt-4 flex-col gap-2" aria-label="Right-sizing">
      <header className="flex h-7 items-center gap-2">
        <h2 className="text-[13px] font-medium text-fg">Right-sizing</h2>
        <span className="text-xs text-fg-subtle tabular-nums">{list ? `${rows.length} · updated ${ago(list.computedAt)}` : " "}</span>
        <span className="flex-1" />
        <Button size="xs" variant="ghost" icon={RefreshCw} onClick={recompute}>
          Refresh
        </Button>
      </header>
      {q.isPending ? (
        <div className="flex flex-col gap-1.5">
          {[0, 1, 2].map((i) => (
            <Skeleton key={i} className="h-12 rounded-md" />
          ))}
        </div>
      ) : q.isError ? (
        <Problem error={q.error} onRetry={() => q.refetch()} />
      ) : rows.length === 0 ? (
        <div className="flex h-12 items-center gap-2 rounded-md bg-tint/[0.03] px-3 text-[13px] text-fg-muted">
          <Gauge size={15} className="text-success" />
          Everything is sized right for the last {Math.round((list?.windowMs ?? 0) / 86_400_000)} days.
        </div>
      ) : (
        <ul className="flex flex-col">
          {rows.map((sg) => (
            <Row
              key={sg.id}
              sg={sg}
              envId={envId}
              list={list!}
              refresh={refresh}
              open={open === sg.id || (!!open && open.endsWith("~") && sg.id.startsWith(open))}
              onToggle={() => setOpen(open === sg.id ? undefined : sg.id)}
            />
          ))}
        </ul>
      )}
      {list && (list.notes?.length ?? 0) > 0 && (
        <Disclosure label={`${list.notes!.length} without a suggestion`}>
          {list.notes!.map((n) => (
            <div key={n.resourceId} className="text-fg-muted">
              <span className="font-medium text-fg">{n.name}</span> · {n.text}
            </div>
          ))}
        </Disclosure>
      )}
      {list && (list.dismissed?.length ?? 0) > 0 && (
        <Disclosure label={`${list.dismissed!.length} dismissed`}>
          {list.dismissed!.map((d) => (
            <div key={d.suggestion.id} className="flex h-6 items-center gap-2 text-fg-muted">
              <span className="truncate">{d.suggestion.summary}</span>
              <span className="shrink-0 text-fg-subtle">{d.dismissal.until ? `until ${new Date(d.dismissal.until).toLocaleDateString()}` : "for good"}</span>
              <Button size="xs" variant="ghost" onClick={() => insightApi.undismiss(d.suggestion.id).then(refresh)}>
                Show again
              </Button>
            </div>
          ))}
        </Disclosure>
      )}
    </section>
  );
}
