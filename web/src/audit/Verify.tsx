// The integrity check's result: a reassuring card when the hash chain holds,
// and when it breaks, which entry, what it means and what to do next.
import { Download } from "lucide-react";
import type { VerifyResult } from "@/gen/api/types.gen";
import { PassMark, ProblemCard, type Problem } from "@/tokens/parts";
import { Button } from "@/ui/button";
import { Dialog } from "@/ui/dialog";

export type VerifyState = { result: VerifyResult } | { problem: Problem } | null;

export function VerifyDialog({ state, onClose, retention, onExport }: { state: VerifyState; onClose(): void; retention?: string; onExport(): void }) {
  const r = state && "result" in state ? state.result : undefined;
  return (
    <Dialog
      open={!!state}
      onOpenChange={(o) => !o && onClose()}
      size="sm"
      title={r ? (r.ok ? "The audit log is intact" : `The chain breaks at entry #${r.brokenAt ?? "?"}`) : "Couldn't check the audit log"}
      footer={
        <>
          {r && !r.ok && (
            <Button size="sm" icon={Download} onClick={onExport}>
              Export JSONL now
            </Button>
          )}
          <Button size="sm" variant="primary" onClick={onClose}>
            Done
          </Button>
        </>
      }
    >
      {state && "problem" in state ? (
        <ProblemCard problem={state.problem} />
      ) : r?.ok ? (
        <div className="flex items-start gap-3">
          <PassMark pass />
          <div className="flex flex-col gap-1.5 text-pretty">
            <p className="text-fg">
              Checked <span className="tabular">{r.checked.toLocaleString()}</span> {r.checked === 1 ? "entry" : "entries"}. Every one matches its hash and links to the one before it, so nothing was edited or deleted outside Kild.
            </p>
            <p className="text-xs text-fg-subtle">The check starts at the oldest kept entry{retention ? `; entries older than ${retention} are pruned by retention and the chain continues from there` : ""}.</p>
          </div>
        </div>
      ) : r ? (
        <div className="flex items-start gap-3">
          <PassMark pass={false} />
          <div className="flex flex-col gap-2 text-pretty">
            <p className="text-fg">
              Entry <span className="font-mono">#{r.brokenAt}</span> {r.reason ? <>failed: {r.reason}.</> : "doesn't match its hash or its link to the entry before."} {r.checked.toLocaleString()} entries before it are intact.
            </p>
            <p className="text-xs text-fg-muted">This means a row was edited or deleted directly in the database, outside Kild. Kild itself never changes entries: the database refuses updates.</p>
            <ol className="ml-4 list-decimal text-xs text-fg-muted marker:text-fg-subtle">
              <li>Export the log as JSONL now to keep the evidence.</li>
              <li>Find out who had write access to the server's database file (shell access, backups restored by hand).</li>
              <li>Compare with an earlier export or a backup to see what changed around #{r.brokenAt}.</li>
            </ol>
          </div>
        </div>
      ) : null}
    </Dialog>
  );
}
