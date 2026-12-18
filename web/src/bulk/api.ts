// The bulk seam: POST /v1/environments/{id}/bulk. Live: plain fetch with the
// session cookie, problems mapped by toApiError. Mock (?mock=1): runs the same
// operations one by one on the in-browser API, so results look the same.
import { api, ApiError } from "@/api/api";
import { toApiError } from "@/api/http";
import { bootMode } from "@/app/boot";
import { qk } from "@/api/queries";
import type { EnvironmentView } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { dependentsFirst } from "@/canvas/dependents";
import type { BulkAction, BulkResponse, BulkResult } from "./logic";

async function live(envId: string, action: BulkAction, resourceIds: string[], confirm: boolean, removeDependencies: boolean): Promise<BulkResponse> {
  let res: Response;
  try {
    res = await fetch(`/v1/environments/${encodeURIComponent(envId)}/bulk`, {
      method: "POST",
      credentials: "include",
      headers: { Accept: "application/json, application/problem+json", "Content-Type": "application/json", "Idempotency-Key": crypto.randomUUID() },
      body: JSON.stringify({ action, resourceIds, confirm: confirm || undefined, removeDependencies: removeDependencies || undefined }),
    });
  } catch {
    throw new ApiError(0, "Can't reach the Kild server", "The request didn't get an answer. Check that `kild server` is running (sudo systemctl status kild) and that this address is right.");
  }
  const text = await res.text();
  let body: unknown = text;
  try {
    body = JSON.parse(text);
  } catch {
    // not JSON: toApiError uses short text as the detail
  }
  if (!res.ok) throw toApiError(body, res);
  const r = body as BulkResponse;
  return { ...r, results: r.results ?? [] };
}

async function mock(envId: string, action: BulkAction, ids: string[], removeDependencies: boolean): Promise<BulkResponse> {
  // Like the server: one at a time, dependents first (a delete may stage edits on others).
  if (action === "delete") ids = dependentsFirst(queryClient.getQueryData<EnvironmentView>(qk.env(envId))?.resources ?? [], ids);
  const results: BulkResult[] = [];
  for (const resourceId of ids)
    results.push(
      await (async () => {
      try {
        if (action === "redeploy") return { resourceId, ok: true, deploymentId: (await api.redeploy(resourceId)).id };
        if (action === "restart") await api.restart(resourceId);
        if (action === "delete") await api.stageDelete(envId, resourceId, { removeDependencies });
        return { resourceId, ok: true };
      } catch (e) {
        return { resourceId, ok: false, code: e instanceof ApiError ? e.code : "failed", message: e instanceof Error ? e.message : String(e) };
      }
      })(),
    );
  const failed = results.filter((r) => !r.ok).length;
  return { action, results, succeeded: results.length - failed, failed };
}

export function bulk(envId: string, action: BulkAction, resourceIds: string[], confirm = false, removeDependencies = false): Promise<BulkResponse> {
  return bootMode() === "mock" ? mock(envId, action, resourceIds, removeDependencies) : live(envId, action, resourceIds, confirm, removeDependencies);
}
