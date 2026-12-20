// The canvas delete confirmation for key-value stores (canvas/ops remove).
// Kept apart from ops.ts so canvas/ops can import it without an import cycle.
import type { Resource } from "@/api/types";
import { bytes } from "@/lib/format";
import { confirm } from "@/ui/confirm";
import { kvApi } from "./api";
import { compact, span } from "./logic";

/**
 * Says how many keys the stores among `ids` hold and how long they are kept
 * after the delete is deployed, so undoing it in that time brings them back.
 * True to go on; no deployed store among them: true at once.
 */
export async function confirmKVDeletes(resources: readonly Resource[], ids: readonly string[]): Promise<boolean> {
  const stores = resources.filter((r) => r.kind === "kv" && ids.includes(r.id));
  if (!stores.length) return true;
  const views = (await Promise.all(stores.map((r) => kvApi.view(r.id).catch(() => null)))).filter((v) => v !== null);
  if (!views.length) return true; // none deployed: the delete only drops it from the draft, nothing to lose
  const keys = views.reduce((n, v) => n + v.stats.keys, 0);
  const size = views.reduce((n, v) => n + v.stats.sizeBytes, 0);
  const one = stores.length === 1;
  const them = one ? "it" : "them";
  return confirm({
    title: one ? `Delete ${stores[0]!.name}?` : `Delete ${stores.length} key-value stores?`,
    body: keys
      ? `${one ? "It holds" : "They hold"} ${compact(keys)} ${keys === 1 ? "key" : "keys"} (${bytes(size)}). When you deploy, services that use ${them} get 404 at once, but the keys are kept for ${span(views[0]!.graceMs)} (kv.delete_grace): undoing the delete in that time brings them back. After that they are erased for good. Export first to keep a copy. Staged, so you can still discard it in Review.`
      : `${one ? "It is" : "They are"} empty. When you deploy, services that use ${them} get 404 at once. Staged, so you can still discard it in Review.`,
    confirmLabel: one ? "Delete store" : "Delete stores",
    danger: true,
  });
}
