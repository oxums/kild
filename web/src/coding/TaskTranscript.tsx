// One coding task's transcript, live: text, compact tool chips, the state
// line, and the change that waits for a person (HeldChange). The Coding page
// and the automations page show the same one.
import { Code2 } from "lucide-react";
import { useEffect, useRef, useState } from "react";
import { Markdown } from "@/assistant/Markdown";
import { ToolChip } from "@/assistant/ToolChip";
import { duration } from "@/lib/format";
import { useSetting } from "@/settings/store";
import { errText } from "@/traces/http";
import { Button } from "@/ui/button";
import { EmptyState } from "@/ui/empty-state";
import { Skeleton } from "@/ui/skeleton";
import { SpinnerClassic, SpinnerTrace } from "@/ui/spinners";
import type { CodingTask, CodingTaskView } from "./api";
import { HeldChange } from "./HeldChange";
import { blocksOf, booting, busy, stateLabel } from "./logic";
import { useCodingLive, useCodingTask } from "./queries";

export function TaskTranscript({ taskId, environmentId }: { taskId: string; environmentId: string }) {
  useCodingLive(environmentId);
  const q = useCodingTask(taskId);
  if (q.isPending) return <Skeleton className="m-4 h-24 rounded-md" />;
  if (!q.data) return <EmptyState icon={Code2} title="Couldn't load the task" body={errText(q.error)} action={<Button size="sm" onClick={() => q.refetch()}>Try again</Button>} />;
  return <Transcript v={q.data} />;
}

function Transcript({ v }: { v: CodingTaskView }) {
  const t = v.task;
  const digest = t.state === "held" ? t.hold?.digest : undefined;
  const blocks = blocksOf(v.events ?? []);
  const slowAfter = useSetting("ui.coding.slow_after");
  const scroller = useRef<HTMLDivElement>(null);
  const stick = useRef(true);
  const change = useRef<HTMLDivElement>(null);
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    if (!busy(t.state)) return;
    const i = setInterval(() => setNow(Date.now()), 5000);
    return () => clearInterval(i);
  }, [t.state]);
  useEffect(() => {
    const el = scroller.current;
    if (el && stick.current) el.scrollTo({ top: el.scrollHeight });
    // oxlint-disable-next-line react-hooks/exhaustive-deps, react/exhaustive-effect-dependencies -- follow the transcript as it grows
  }, [v.events]);
  // A waiting change is read from its top: the end of the transcript is its buttons.
  useEffect(() => {
    if (digest && scroller.current && change.current) scroller.current.scrollTop = change.current.offsetTop - scroller.current.offsetTop;
  }, [digest]);
  const lastAt = Math.max(Date.parse(t.updatedAt) || 0, Date.parse(v.events?.[v.events.length - 1]?.at ?? "") || 0);
  const quiet = t.state === "working" && now - lastAt > slowAfter;
  return (
    <div
      ref={scroller}
      onScroll={(e) => {
        const el = e.currentTarget;
        stick.current = el.scrollHeight - el.scrollTop - el.clientHeight < 40;
      }}
      className="flex min-h-0 flex-1 flex-col gap-3 overflow-y-auto px-4 py-4 text-[13px]"
    >
      <Bubble text={t.prompt} />
      {blocks.map((b, i) =>
        b.kind === "tools" ? (
          <div key={i} className="-mx-1.5 flex min-w-0 flex-col">
            {b.tools.map((x) => (
              <ToolChip key={x.id} t={x} />
            ))}
          </div>
        ) : b.kind === "user" ? (
          <Bubble key={i} text={b.text} />
        ) : b.kind === "error" ? (
          <p key={i} role="alert" className="rounded-md bg-danger/10 px-3 py-2 text-danger">
            {b.text}
          </p>
        ) : (
          <div key={i} className="k-rise text-fg">
            <Markdown text={b.text} streaming={t.state === "working" && i === blocks.length - 1} />
          </div>
        ),
      )}
      <Status t={t} quiet={quiet} lastAt={lastAt} now={now} />
      <div ref={change} className="shrink-0 empty:hidden">
        <HeldChange task={t} />
      </div>
    </div>
  );
}

function Bubble({ text }: { text: string }) {
  return <p className="max-w-[85%] self-end rounded-[14px] bg-surface-2 px-3 py-2 whitespace-pre-wrap text-fg">{text}</p>;
}

/** The state line under the transcript: what it does now, what went wrong, or that it may be stuck. */
function Status({ t, quiet, lastAt, now }: { t: CodingTask; quiet: boolean; lastAt: number; now: number }) {
  if (t.state === "failed") return <p role="alert" className="rounded-md bg-danger/10 px-3 py-2 text-pretty text-danger">{t.message || "It failed."}</p>;
  if (t.state === "held") return null; // HeldChange says it
  if (!busy(t.state)) return t.message ? <p className="text-2xs text-fg-subtle">{t.message}</p> : null;
  return (
    <div className="flex items-center gap-2 text-2xs text-fg-subtle" aria-live="polite">
      {booting(t.state) ? <SpinnerTrace size={14} className="text-building" /> : <SpinnerClassic size={14} className="text-building" />}
      <span>{t.message || stateLabel[t.state]}</span>
      {quiet && (
        <span className="text-warning">
          · Quiet for {duration(now - lastAt)}. A long command may still be running; Stop it if it looks stuck (ui.coding.slow_after).
        </span>
      )}
    </div>
  );
}
