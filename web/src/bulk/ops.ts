// Runs a bulk action: confirm (typed, for stop; a staged delete is confirmed on Deploy), one request for
// every resource, then a toast with the per-resource results and a "Retry
// failed" that reruns only the ones that failed.
import { api, ApiError } from "@/api/api";
import { qk } from "@/api/queries";
import type { EnvironmentView } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { confirm } from "@/ui/confirm";
import { toast } from "@/ui/toast";
import { dependentsOf, type DependentRow } from "@/canvas/dependents";
import { confirmDependents } from "@/canvas/DependentsPrompt";
import { volumeIn } from "@/canvas/attach";
import { askCache } from "@/cache/service";
import { bulk } from "./api";
import { confirmCopy, confirmPhrase, isDangerous, summarize, verbOf, type BulkAction } from "./logic";

const nameOf = (envId: string) => (id: string) => {
  const v = queryClient.getQueryData<EnvironmentView>(qk.env(envId));
  return v?.resources.find((r) => r.id === id)?.name ?? volumeIn(v, id)?.volume.name ?? id;
};

/** Undo for staged deletes: discards those changes from the draft again. */
function undoDeletes(envId: string, ids: string[], cs: unknown, dependents: DependentRow[]) {
  const changes = (cs as { changes?: { id: string; op: string; resourceId: string }[] } | undefined)?.changes ?? [];
  const toDiscard = changes.filter((c) => c.op === "delete" && ids.includes(c.resourceId)).map((c) => c.id);
  if (!toDiscard.length) return undefined;
  return async () => {
    for (const c of toDiscard) await api.discardChange(envId, c);
    for (const d of dependents) await api.stageUpdate(envId, d.resource.id, { dependsOn: d.before });
    await queryClient.invalidateQueries({ queryKey: qk.env(envId) });
  };
}

/** `without`: a redeploy builds these without the cache; not given, failed builds ask. */
export async function runBulk(envId: string, action: BulkAction, ids: string[], without?: string[]): Promise<void> {
  if (!envId || !ids.length) return;
  const names = ids.map(nameOf(envId));
  const danger = isDangerous(action);
  const c = confirmCopy(action, names);
  // A delete only stages (with Undo); Deploy asks before anything is removed (applyOrConfirm), so only stop asks here.
  if (danger && action !== "delete") {
    const ok = await confirm({ title: c.title, body: c.body, confirmLabel: c.label, danger, typeToConfirm: confirmPhrase(action, ids.length) });
    if (!ok) return;
  }
  // A delete others wait for (dependsOn) asks whether to drop the dependency too (canvas/DependentsPrompt).
  const dependents = action === "delete" ? dependentsOf(queryClient.getQueryData<EnvironmentView>(qk.env(envId))?.resources ?? [], ids) : [];
  if (dependents.length && !(await confirmDependents(names, dependents))) return;
  const fresh = without ?? (action === "redeploy" ? await askCache(envId, ids) : []);
  if (!fresh) return;
  const v = verbOf(action);
  try {
    await toast.promise(bulk(envId, action, ids, danger, dependents.length > 0, fresh), {
      loading: `${v.doing} ${ids.length === 1 ? names[0] : `${ids.length} services`}…`,
      success: (res) => {
        const s = summarize(action, res, nameOf(envId));
        return {
          title: s.title,
          description: s.description,
          tone: s.tone,
          duration: s.failedIds.length ? Infinity : undefined,
          action: s.failedIds.length ? { label: "Retry failed", onClick: () => void runBulk(envId, action, s.failedIds, fresh.filter((id) => s.failedIds.includes(id))) } : undefined,
          undo: action === "delete" && !s.failedIds.length ? undoDeletes(envId, ids, res.changeset, dependents) : undefined,
        };
      },
      error: (e) => ({ title: e instanceof ApiError ? e.message : v.failed, description: e instanceof ApiError ? e.detail : String(e), duration: Infinity }),
    });
  } catch {
    // shown by the toast
  } finally {
    // Statuses arrive live; a delete staged removals into the draft, which isn't broadcast.
    if (action === "delete") void queryClient.invalidateQueries({ queryKey: qk.env(envId) });
  }
}
