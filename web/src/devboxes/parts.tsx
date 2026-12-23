// Small pieces shared by the dev box cards and the detail: the state mark
// (a dot, or loading.dev's trace or classic spinner in the same 14px box)
// and the idle countdown.
import { useEffect, useState } from "react";
import { queryClient } from "@/app/queryClient";
import { cn } from "@/lib/cn";
import { useSetting } from "@/settings/store";
import { SpinnerClassic, SpinnerTrace } from "@/ui/spinners";
import { toneText } from "@/ui/status";
import type { Devbox } from "./api";
import { idleOf, logTone, spinnerOf, stateTone } from "./logic";
import { qks } from "./queries";

export function StateMark({ b }: { b: Pick<Devbox, "state" | "step"> }) {
  const sp = spinnerOf(b);
  const tone = toneText[stateTone(b.state)];
  // One fixed 14px box for every mark: a spinner replacing a dot never moves the text.
  return (
    <span className="grid size-3.5 shrink-0 place-items-center">
      {sp === "trace" ? (
        <SpinnerTrace size={14} className="text-building" />
      ) : sp === "classic" ? (
        <SpinnerClassic size={14} className={tone} />
      ) : (
        <span className={cn("size-1.5 rounded-full bg-current transition-colors duration-[calc(300ms*var(--k-dur,1))]", tone)} />
      )}
    </span>
  );
}

const logCls = { step: "text-fg", done: "text-live", error: "text-danger" };

/** The lines of a setup or prebuild log, steps and errors standing out. */
export const LogLines = ({ lines }: { lines: string[] }) => {
  return lines.map((l, i) => {
    const tone = logTone(l);
    // oxlint-disable-next-line react/no-array-index-key -- the log only grows at its end
    return <div key={i} className={tone ? logCls[tone] : undefined}>{l}</div>;
  });
};

/** Re-renders every ui.devboxes.countdown_tick while mounted. */
export function useNow(on: boolean) {
  const tick = useSetting("ui.devboxes.countdown_tick");
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    if (!on) return;
    const i = setInterval(() => setNow(Date.now()), tick);
    return () => clearInterval(i);
  }, [on, tick]);
  return now;
}

/** The idle line: "Stops in 12m 05s" (a warning under ui.devboxes.idle_warning), or why it is not counting. */
export function IdleLine({ b, className }: { b: Devbox; className?: string }) {
  const warn = useSetting("ui.devboxes.idle_warning");
  const now = useNow(b.state === "running" && !!b.idleAt);
  const idle = idleOf(b, now, warn);
  const due = idle?.kind === "counting" && idle.ms === 0;
  useEffect(() => {
    // At zero the sandbox pauses without a devbox.updated event: ask once for the new state.
    if (due) void queryClient.invalidateQueries({ queryKey: qks.list(b.projectId) });
  }, [due, b.projectId]);
  if (!idle) return null;
  return (
    <span className={cn("tabular-nums transition-colors duration-[calc(200ms*var(--k-dur,1))]", idle.kind === "counting" && idle.soon ? "text-warning" : "text-fg-subtle", className)}>
      {idle.text}
    </span>
  );
}
