// The log of a rehearsal, an upgrade or a way back, followed while it runs
// (GET /v1/restores/{id}/logs), in the shared log view.
import { useEffect, useState } from "react";
import { problemOf } from "@/backups/logic";
import { ProblemCard } from "@/backups/parts";
import { parseLogText } from "@/backups/RunLogs";
import type { LogEntry } from "@/live/logs";
import { LogView } from "@/logs/LogView";
import { getSetting } from "@/settings/store";
import { Dialog } from "@/ui/dialog";
import { SpinnerScan } from "@/ui/spinners";
import { upgradeApi } from "./upgrade-logic";
import { UpgradeHelp } from "./upgrade-ops";

export function UpgradeLog({ runId, resourceId, name, open, onClose }: { runId: string; resourceId: string; name: string; open: boolean; onClose(): void }) {
  const [lines, setLines] = useState<LogEntry[]>([]);
  const [loading, setLoading] = useState(true);
  const [problem, setProblem] = useState<unknown>(null);

  useEffect(() => {
    const ac = new AbortController();
    const cap = getSetting("ui.backups.log_lines");
    let partial = "";
    const add = (text: string) => setLines((l) => [...l, ...parseLogText(text, l.at(-1)?.seq ?? 0)].slice(-cap));
    upgradeApi
      .logs(
        runId,
        (chunk) => {
          if (ac.signal.aborted) return;
          const text = partial + chunk;
          const cut = text.lastIndexOf("\n") + 1;
          partial = text.slice(cut);
          if (!cut) return;
          setLoading(false);
          add(text.slice(0, cut));
        },
        ac.signal,
      )
      .then(() => {
        if (ac.signal.aborted) return;
        if (partial) add(partial);
        setLoading(false);
      })
      .catch((err: unknown) => {
        if (ac.signal.aborted) return;
        setProblem(err);
        setLoading(false);
      });
    return () => ac.abort();
  }, [runId]);

  return (
    <Dialog open={open} onOpenChange={(o) => !o && onClose()} title={`Upgrade log of ${name}`} description={<span className="font-mono text-2xs">{runId}</span>} size="lg">
      <div className="h-[min(520px,60vh)]">
        {problem && !lines.length ? (
          <ProblemCard problem={problemOf(problem)} actions={<UpgradeHelp />} />
        ) : loading && !lines.length ? (
          <div className="grid h-full place-items-center text-fg-subtle" aria-busy>
            <span className="flex items-center gap-2 text-xs">
              <SpinnerScan size={16} /> Fetching the log…
            </span>
          </div>
        ) : (
          <LogView viewKey={`upgrade:${runId}`} lines={lines} resourceId={resourceId} name={name} empty={<span className="text-xs text-fg-subtle">Nothing is written to this log yet.</span>} className="h-full" />
        )}
      </div>
    </Dialog>
  );
}
