// The environment's reference catalog: one request for everything a variable
// value can reference (GET /v1/environments/{id}/variables/catalog), cached by
// TanStack Query and refetched when the environment changes (never polled).
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { api } from "@/api/api";
import type { ID } from "@/api/types";
import { useTopic } from "@/live/LiveProvider";
import { useSetting } from "@/settings/store";

export const catalogKey = (envId: ID) => ["variable-catalog", envId] as const;

/** Event kinds on env.<id> that can change what is referenceable. */
const CHANGES = new Set(["resource.created", "resource.updated", "resource.deleted", "variables.changed", "changeset.updated", "environment.updated"]);

export function useVarCatalog(envId: ID) {
  const qc = useQueryClient();
  const stale = useSetting("ui.vars.catalog_stale");
  useTopic(`env.${envId}`, (ev) => {
    if (CHANGES.has(ev.kind)) void qc.invalidateQueries({ queryKey: catalogKey(envId) });
  });
  return useQuery({ queryKey: catalogKey(envId), queryFn: () => api.variableCatalog(envId), staleTime: stale });
}
