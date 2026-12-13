// A backup run's log in the shared LogView: streamed from
// GET /v1/backups/{id}/logs (text), the scan spinner while the first lines
// arrive, following new lines while the run goes.
import { useEffect, useState } from "react";
import type { LogEntry } from "@/live/logs";
import { LogView } from "@/logs/LogView";
import { getSetting } from "@/settings/store";
import { Dialog } from "@/ui/dialog";
import { SpinnerScan } from "@/ui/spinners";
import { backups } from "./api";
import { problemOf } from "./logic";
import { ProblemCard } from "./parts";
import type { Problem } from "./types";

// core/backup writes "2006-01-02 15:04:05  text" in UTC; RFC 3339 stamps work too.
const STAMP = /^(\d{4}-\d{2}-\d{2})[T ](\d{2}:\d{2}:\d{2}(?:\.\d+)?)(Z|[+-]\d{2}:?\d{2})?\s+/;

/** Text lines → log entries; a leading time (UTC unless it names a zone) becomes the entry's time. */
export function parseLogText(text: string, startSeq: number): LogEntry[] {
  return text
    .split("\n")
    .filter((l) => l.length)
    .map((line, i) => {
      const m = STAMP.exec(line);
      return { seq: startSeq + i + 1, timeMs: m ? Date.parse(`${m[1]}T${m[2]}${m[3] ?? "Z"}`) : Date.now(), stream: /\b(?:ERROR|FAILED)\b/.test(line) ? "stderr" : "stdout", text: m ? line.slice(m[0].length) : line, deploymentId: "" };
    });
}

export function RunLogsDialog({ backupId, name, resourceId, open, onClose }: { backupId: string; name: string; resourceId: string; open: boolean; onClose(): void }) {
  const [lines, setLines] = useState<LogEntry[]>([]);
  const [loading, setLoading] = useState(true);
  const [problem, setProblem] = useState<Problem | null>(null);

  useEffect(() => {
    const ac = new AbortController();
    let partial = "";
    const cap = getSetting("ui.backups.log_lines");
    backups
      .logs(
        backupId,
        (chunk) => {
          const text = partial + chunk;
          const cut = text.lastIndexOf("\n");
          partial = cut < 0 ? text : text.slice(cut + 1);
          if (cut < 0) return;
          setLoading(false);
          setLines((l) => {
            const next = [...l, ...parseLogText(text.slice(0, cut), l.at(-1)?.seq ?? 0)];
            return next.length > cap ? next.slice(next.length - cap) : next;
          });
        },
        ac.signal,
      )
      .then(() => {
        if (partial) setLines((l) => [...l, ...parseLogText(partial, l.at(-1)?.seq ?? 0)]);
        setLoading(false);
      })
      .catch((err) => {
        if (ac.signal.aborted) return;
        setProblem(problemOf(err));
        setLoading(false);
      });
    return () => ac.abort();
  }, [backupId]);

  return (
    <Dialog open={open} onOpenChange={(o) => !o && onClose()} title={`Log of ${name}`} description={<span className="font-mono text-2xs">{backupId}</span>} size="lg">
      <div className="h-[min(520px,60vh)]">
        {problem ? (
          <ProblemCard problem={problem} />
        ) : loading && !lines.length ? (
          <div className="grid h-full place-items-center text-fg-subtle" aria-busy>
            <span className="flex items-center gap-2 text-xs">
              <SpinnerScan size={16} /> Fetching the log…
            </span>
          </div>
        ) : (
          <LogView viewKey={`backup:${backupId}`} lines={lines} resourceId={resourceId} name={name} empty={<span className="text-xs text-fg-subtle">This run wrote no log lines.</span>} className="h-full" />
        )}
      </div>
    </Dialog>
  );
}
