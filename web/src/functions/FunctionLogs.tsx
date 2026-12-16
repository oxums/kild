// A function's logs, live: what each invocation printed (stream "function",
// "stderr" on failures) in the shared LogView, from the resource's log ring.
import { api } from "@/api/api";
import { useTopic } from "@/live/LiveProvider";
import { useLogLines } from "@/live/logs";
import { LogView } from "@/logs/LogView";
import { SpinnerScan } from "@/ui/spinners";
import type { FunctionView } from "./api";

export function FunctionLogs({ fn }: { fn: FunctionView }) {
  useTopic(`resource.${fn.id}.logs`);
  const { lines } = useLogLines(fn.id);
  return (
    <LogView
      className="h-[420px]"
      viewKey={`fn:${fn.id}`}
      lines={lines}
      resourceId={fn.id}
      name={`${fn.name} logs`}
      loadOlder={(beforeSeq, q) => api.logs(fn.id, { ...q, beforeSeq })}
      empty={
        <div className="flex flex-col items-center gap-2 text-xs text-fg-subtle">
          <SpinnerScan size={20} className="text-fg-muted" />
          Waiting for the function to log something…
        </div>
      }
    />
  );
}
