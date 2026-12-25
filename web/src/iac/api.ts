// A project as code (core/api/ops_iac.go) and what another tool manages
// (core/api/ops_iac_resource.go, D376). Mock (?mock=1): src/mock/iac.ts.
import { keepPreviousData, useQuery } from "@tanstack/react-query";
import { useEnvironmentView } from "@/api/queries";
import { enc, get, send } from "@/envs/api";
import { backendOf } from "@/traces/http";

export type CodeFormat = "yaml" | "terraform";
export interface ProjectCode {
  content: string;
  environments: string[];
}
export interface Managed {
  id: string;
  by: string;
  since: string;
}

const live = {
  code: (projectId: string, format: CodeFormat) => get<ProjectCode>(`/v1/projects/${enc(projectId)}/iac/pull?format=${format}`),
  managed: async (envId: string) => (await get<{ items: Managed[] }>(`/v1/environments/${enc(envId)}/iac/managed`)).items,
  forget: (envId: string, id: string) => send<void>("DELETE", `/v1/environments/${enc(envId)}/iac/managed/${enc(id)}`),
};
export type IacApi = typeof live;

export const { api: iacApi, setOverride: setIacApi } = backendOf<IacApi>(live, () => import("@/mock/iac").then((m) => m.mockIac()));

export const managedKey = (envId: string) => ["iac-managed", envId] as const;

/** What a tool like Terraform manages in this environment. One request per environment and revision, for all its panels. */
export function useManaged(envId: string) {
  const revision = useEnvironmentView(envId).data?.environment.headRevision;
  return useQuery({ queryKey: [...managedKey(envId), revision], queryFn: () => iacApi.managed(envId), enabled: !!envId && revision !== undefined, placeholderData: keepPreviousData });
}
