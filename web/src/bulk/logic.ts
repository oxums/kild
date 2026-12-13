// Bulk actions on several resources (docs/12-ui-ux.md #21): the copy, the
// typed confirmation and the per-resource result summary. Pure, so tested.
export type BulkAction = "redeploy" | "restart" | "stop" | "delete";

export interface BulkResult {
  resourceId: string;
  name?: string;
  ok: boolean;
  deploymentId?: string;
  code?: string;
  message?: string;
}

export interface BulkResponse {
  action: string;
  results: BulkResult[];
  succeeded: number;
  failed: number;
  changeset?: unknown;
}

const verbs: Record<BulkAction, { label: string; doing: string; done: string; failed: string }> = {
  redeploy: { label: "Redeploy", doing: "Redeploying", done: "redeploying", failed: "Couldn't redeploy" },
  restart: { label: "Restart", doing: "Restarting", done: "restarted", failed: "Couldn't restart" },
  stop: { label: "Stop", doing: "Stopping", done: "stopped", failed: "Couldn't stop" },
  delete: { label: "Delete", doing: "Staging the delete of", done: "staged for deletion", failed: "Couldn't delete" },
};

export const verbOf = (a: BulkAction) => verbs[a];

/** stop and delete need a typed confirmation (the server answers 428 without confirm). */
export const isDangerous = (a: BulkAction) => a === "stop" || a === "delete";

/** What the user types to confirm, e.g. "stop 3" (the existing multi-delete pattern in canvas/ops.ts). */
export const confirmPhrase = (a: BulkAction, count: number) => `${a} ${count}`;

export function confirmCopy(a: BulkAction, names: string[]): { title: string; body: string; label: string } {
  const n = names.length;
  const list = n > 6 ? `${names.slice(0, 5).join(", ")} and ${n - 5} more` : names.join(", ");
  if (a === "stop")
    return { title: `Stop ${n} services?`, body: `${list} stop serving until you redeploy or restart them. Their data and settings stay.`, label: `Stop ${n}` };
  if (a === "delete")
    return {
      title: `Delete ${n} services?`,
      body: `${list} stop and their data is removed when you deploy. Staged, so you can still discard it in Review.`,
      label: `Delete ${n}`,
    };
  return { title: `${verbs[a].label} ${n} services?`, body: list, label: `${verbs[a].label} ${n}` };
}

/** The toast after a bulk run: success, partial, or failure, naming the failures and why. */
export function summarize(a: BulkAction, r: BulkResponse, nameOf: (id: string) => string, maxShown = 3): { title: string; description?: string; tone: "success" | "danger" | "info"; failedIds: string[] } {
  const v = verbs[a];
  const failed = r.results.filter((x) => !x.ok);
  const failedIds = failed.map((x) => x.resourceId);
  const total = r.results.length;
  const name = (x: BulkResult) => x.name || nameOf(x.resourceId);
  if (!failed.length) {
    const subject = total === 1 ? name(r.results[0]!) : `${total} services`;
    return { title: `${subject} ${total === 1 ? "is" : "are"} ${v.done}`, description: a === "delete" ? "Staged. Deploy to apply." : undefined, tone: "success", failedIds };
  }
  const lines = failed.slice(0, maxShown).map((x) => `${name(x)}: ${x.message || x.code || "failed"}`);
  if (failed.length > maxShown) lines.push(`and ${failed.length - maxShown} more`);
  const title = failed.length === total ? `${v.failed} ${total === 1 ? name(failed[0]!) : `any of ${total} services`}` : `${total - failed.length} of ${total} ${v.done}, ${failed.length} failed`;
  return { title, description: lines.join("\n"), tone: failed.length === total ? "danger" : "info", failedIds };
}
