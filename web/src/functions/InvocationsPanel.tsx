// A function's invocations, newest first and live: trigger, status, path,
// duration, when; a row opens to its error and first log lines. Right-click
// (or the row's menu) replays it in Test, copies its ID, jumps to the logs or opens its trace.
import { ArrowLeftRight, CalendarClock, ChevronRight, Copy, FlaskConical, Globe, History, Inbox, Repeat, ScrollText, Waypoints } from "lucide-react";
import { Link, useRouter } from "@tanstack/react-router";
import { AnimatePresence, motion } from "motion/react";
import { useState } from "react";
import { queryClient } from "@/app/queryClient";
import { mentionItem, traceMention } from "@/assistant/mention-menu";
import { cn } from "@/lib/cn";
import { ago, duration } from "@/lib/format";
import { useReduce, useSpring } from "@/lib/motion";
import { copyText } from "@/panel/CopyButton";
import { errorText } from "@/panel/ops";
import { getSetting } from "@/settings/store";
import { Button } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { EmptyState } from "@/ui/empty-state";
import { Skeleton } from "@/ui/skeleton";
import { toast } from "@/ui/toast";
import { functionsApi, type FunctionView, type Invocation } from "./api";
import { toneOf } from "./logic";
import { olderCursor, qkf, useInvocations } from "./queries";
import { emptyTest, type TestState } from "./TestPanel";

const icons = { http: Globe, schedule: CalendarClock, queue: Inbox, test: FlaskConical } as const;
const toneCls = { ok: "text-live", warn: "text-warning", error: "text-danger" };

export function InvocationsPanel({ fn, onReplay, onLogs }: { fn: FunctionView; onReplay(t: TestState): void; onLogs(): void }) {
  const { data, isPending, error, refetch } = useInvocations(fn.id);
  const [open, setOpen] = useState<string | null>(null);

  if (isPending)
    return (
      <div className="flex flex-col gap-1">
        {[0, 1, 2, 3].map((i) => (
          <Skeleton key={i} className="h-9 rounded-md" />
        ))}
      </div>
    );
  if (error)
    return (
      <EmptyState
        icon={History}
        title="Couldn't load the invocations"
        body={errorText(error)}
        action={
          <Button size="sm" onClick={() => refetch()}>
            Try again
          </Button>
        }
      />
    );
  if (!data?.length) return <EmptyState icon={History} title="No invocations yet" body="Every call, schedule firing and queue batch shows here as it happens. Run a test to see one now." />;

  const loadMore = async () => {
    try {
      const page = await functionsApi.invocations(fn.id, olderCursor.get(fn.id), getSetting("ui.functions.invocations.page"));
      olderCursor.set(fn.id, page.next ?? "");
      queryClient.setQueryData<Invocation[]>(qkf.invocations(fn.id), (l) => [...(l ?? []), ...page.items.filter((x) => !l?.some((y) => y.id === x.id))]);
    } catch (e) {
      toast({ title: "Couldn't load older invocations", description: errorText(e), tone: "danger" });
    }
  };

  return (
    <div className="flex flex-col">
      <ul className="flex flex-col">
        {data.map((inv) => (
          <Row key={inv.id} inv={inv} open={open === inv.id} toggle={() => setOpen(open === inv.id ? null : inv.id)} onReplay={() => onReplay(replayOf(inv))} onLogs={onLogs} />
        ))}
      </ul>
      {!!olderCursor.get(fn.id) && (
        <Button size="sm" variant="ghost" className="mt-2 self-center" onClick={loadMore}>
          Load older
        </Button>
      )}
    </div>
  );
}

/** A replay of an HTTP call keeps its method and path; others go back to their trigger with defaults. */
function replayOf(inv: Invocation): TestState {
  if (inv.websocket) return { ...emptyTest, trigger: "websocket", path: inv.path || "/", protocols: inv.websocket.protocol ?? "" };
  if (inv.trigger === "http" || inv.trigger === "test") return { ...emptyTest, trigger: "http", method: inv.method || "GET", path: inv.path || "/" };
  if (inv.trigger === "schedule") return { ...emptyTest, trigger: "schedule", cron: inv.detail ?? "" };
  return { ...emptyTest, trigger: "queue" };
}

function Row({ inv, open, toggle, onReplay, onLogs }: { inv: Invocation; open: boolean; toggle(): void; onReplay(): void; onLogs(): void }) {
  const I = inv.websocket ? ArrowLeftRight : (icons[inv.trigger as keyof typeof icons] ?? Globe);
  const tone = toneOf(inv);
  const spring = useSpring("snappy");
  const reduce = useReduce();
  // Traced invocations (functions.telemetry.*) link to their trace; outside a router (tests) there is none.
  const router = useRouter({ warn: false }) as ReturnType<typeof useRouter> | undefined;
  const projectId = router?.state.location.pathname.match(/^\/p\/([^/]+)/)?.[1];
  const trace = projectId && inv.traceId ? { to: "/p/$projectId/traces/$traceId" as const, params: { projectId, traceId: inv.traceId }, search: { span: inv.spanId || undefined } } : undefined;
  const onContextMenu = useContextMenu(() => [
    { kind: "item", label: "Replay in Test", icon: Repeat, onSelect: onReplay },
    { kind: "item", label: "Show logs", icon: ScrollText, onSelect: onLogs },
    ...(trace ? [{ kind: "item" as const, label: "Open trace", icon: Waypoints, onSelect: () => void router?.navigate(trace) }, mentionItem(traceMention(trace.params.projectId, trace.params))] : []),
    { kind: "separator" },
    { kind: "item", label: "Copy invocation ID", icon: Copy, onSelect: () => void copyText(inv.id, "invocation ID") },
  ]);
  const detail = inv.error || inv.logs?.length || inv.detail || trace;
  return (
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- right-click shortcut only: Replay and Logs are also the panel's tabs, the ID is in the row
    <li onContextMenu={onContextMenu} className="border-b border-line last:border-b-0">
      <button type="button" onClick={toggle} aria-expanded={open} disabled={!detail} className="k-ring flex h-9 w-full items-center gap-2.5 rounded-sm px-2 text-left text-xs transition-colors hover:not-disabled:bg-tint/[0.04]">
        <ChevronRight size={12} aria-hidden className={cn("shrink-0 text-fg-faint transition-transform duration-[calc(180ms*var(--k-dur,1))]", open && "rotate-90", !detail && "opacity-0")} />
        <I size={13} aria-label={inv.trigger} className="shrink-0 text-fg-muted" />
        <span className={cn("w-9 shrink-0 font-mono text-[11px] tabular", toneCls[tone])}>{inv.status || "err"}</span>
        <span className="min-w-0 flex-1 truncate font-mono text-[11px] text-fg">{inv.trigger === "http" || inv.trigger === "test" ? `${inv.websocket ? "WS" : (inv.method ?? "")} ${inv.path ?? ""}` : inv.detail}</span>
        <span className="w-14 shrink-0 text-right text-fg-subtle tabular">{duration(inv.durationMs)}</span>
        <span className="w-16 shrink-0 text-right text-fg-subtle tabular" title={new Date(inv.at).toString()}>
          {ago(inv.at)}
        </span>
      </button>
      <AnimatePresence initial={false}>
        {open && (
          <motion.div initial={reduce ? { opacity: 0 } : { height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={reduce ? { opacity: 0 } : { height: 0, opacity: 0 }} transition={spring} className="overflow-hidden">
            <div className="flex flex-col gap-1.5 px-8 pb-3">
              {inv.error && <p className="text-xs text-danger">{inv.error}</p>}
              {inv.detail && (inv.trigger !== "http" || inv.websocket) && <p className="font-mono text-[11px] text-fg-muted">{inv.detail}</p>}
              {trace && (
                <Link {...trace} className="k-ring inline-flex w-fit items-center gap-1 rounded-sm text-xs text-accent hover:underline">
                  <Waypoints size={12} aria-hidden />
                  Open trace
                </Link>
              )}
              {!!inv.logs?.length && <pre className="max-h-48 overflow-auto rounded-sm bg-surface-2 px-2.5 py-1.5 font-mono text-[11px] leading-[1.5] whitespace-pre-wrap text-fg-muted">{inv.logs.join("\n")}</pre>}
            </div>
          </motion.div>
        )}
      </AnimatePresence>
    </li>
  );
}
