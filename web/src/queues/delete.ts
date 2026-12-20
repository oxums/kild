// The canvas delete confirmation for queues (canvas/ops remove). Kept apart
// from ops.ts so canvas/ops can import it without an import cycle.
import type { Resource } from "@/api/types";
import { confirm } from "@/ui/confirm";
import { queuesApi } from "./api";
import { compact, span } from "./logic";

/**
 * Says how many messages the queues among `ids` hold and how long they are
 * kept after the delete is deployed, so undoing it in that time brings them
 * back. True to go on; no deployed queue among them: true at once.
 */
export async function confirmQueueDeletes(resources: readonly Resource[], ids: readonly string[]): Promise<boolean> {
  const qs = resources.filter((r) => r.kind === "queue" && ids.includes(r.id));
  if (!qs.length) return true;
  const views = (await Promise.all(qs.map((r) => queuesApi.view(r.id).catch(() => null)))).filter((v) => v !== null);
  if (!views.length) return true; // none deployed: the delete only drops it from the draft, nothing to lose
  const total = views.reduce((n, v) => n + v.total, 0);
  const one = qs.length === 1;
  const them = one ? "it" : "them";
  return confirm({
    title: one ? `Delete ${qs[0]!.name}?` : `Delete ${qs.length} queues?`,
    body: total
      ? `${one ? "It holds" : "They hold"} ${compact(total)} ${total === 1 ? "message" : "messages"}. When you deploy, services that use ${them} get 404 at once, but the messages are kept for ${span(views[0]!.graceMs)} (queue.delete_grace): undoing the delete in that time brings them back. After that they are erased for good. Staged, so you can still discard it in Review.`
      : `${one ? "It is" : "They are"} empty. When you deploy, services that use ${them} get 404 at once. Staged, so you can still discard it in Review.`,
    confirmLabel: one ? "Delete queue" : "Delete queues",
    danger: true,
  });
}
