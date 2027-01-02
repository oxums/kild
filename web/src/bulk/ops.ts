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
import { confirmDelete, deletedSays, nounOf } from "@/canvas/DeleteQuestion";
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
  const staged = changes.filter((c) => c.op === "delete" && ids.includes(c.resourceId));
  if (!staged.length) return undefined;
  const gone = ids.filter((id) => !staged.some((c) => c.resourceId === id)); // never deployed: nothing can wait for it again
  return async () => {
    for (const c of staged) await api.discardChange(envId, c.id);
    for (const d of dependents) await api.stageUpdate(envId, d.resource.id, { dependsOn: d.before.filter((x) => !gone.includes(x.service)) });
    await queryClient.invalidateQueries({ queryKey: qk.env(envId) });
  };
}

/** `without`: a redeploy builds these without the cache; not given, failed builds ask. */
export async function runBulk(envId: string, action: BulkAction, ids: string[], without?: string[]): Promise<void> {
  if (!envId || !ids.length) return;
  const names = ids.map(nameOf(envId));
  const noun = nounOf(envId, ids);
  const danger = isDangerous(action);
  const c = confirmCopy(action, names);
  // A delete of what is deployed only stages (with Undo); Deploy asks before anything is removed (applyOrConfirm), so only stop asks here.
  if (danger && action !== "delete") {
    const ok = await confirm({ title: c.title, body: c.body, confirmLabel: c.label, danger, typeToConfirm: confirmPhrase(action, ids.length) });
    if (!ok) return;
  }
  // A delete others wait for (dependsOn), or of what was never deployed and goes at once, asks here.
  const dependents = action === "delete" ? dependentsOf(queryClient.getQueryData<EnvironmentView>(qk.env(envId))?.resources ?? [], ids) : [];
  if (action === "delete" && !(await confirmDelete(envId, ids, dependents))) return;
  const fresh = without ?? (action === "redeploy" ? await askCache(envId, ids) : []);
  if (!fresh) return;
  const v = verbOf(action);
  try {
    await toast.promise(bulk(envId, action, ids, danger, dependents.length > 0, fresh), {
      loading: `${v.doing} ${ids.length === 1 ? names[0] : `${ids.length} ${noun}`}…`,
      success: (res) => {
        const s = summarize(action, res, nameOf(envId));
        const staged = (res.changeset as { changes?: { op: string; resourceId: string }[] } | undefined)?.changes?.filter((c) => c.op === "delete").map((c) => c.resourceId) ?? [];
        const gone = action === "delete" ? res.results.filter((r) => r.ok && !staged.includes(r.resourceId)).map((r) => names[ids.indexOf(r.resourceId)]!) : [];
        const says = action === "delete" && !s.failedIds.length ? deletedSays(noun, names, gone) : s;
        return {
          title: gone.length && s.failedIds.length ? s.title.replace(verbOf(action).done, "deleted") : says.title,
          description: says.description,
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
