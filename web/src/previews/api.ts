// PR environments REST seam (core/api/ops_previews.go). Transport shared with src/envs.
import { enc, get, send } from "@/envs/api";

export type PreviewState = "awaiting_approval" | "active" | "closing";

export interface Preview {
  environmentId: string;
  projectId: string;
  baseEnvironmentId: string;
  source: string;
  repository: string;
  number: number;
  title?: string;
  author?: string;
  headRef?: string;
  headSha?: string;
  fork: boolean;
  state: PreviewState;
  approvedSha?: string;
  approvedBy?: string;
  approvedAt?: string;
  note?: string;
  createdAt: string;
  updatedAt: string;
  name: string;
  baseName?: string;
  urls: { resourceId: string; name: string; url: string }[];
  canAct: boolean;
}

export interface PreviewList {
  previews: Preview[];
  settings: { enabled: boolean; baseEnvironment: string };
}

export const previewsApi = {
  list: async (projectId: string): Promise<PreviewList> => {
    const out = await get<PreviewList>(`/v1/projects/${enc(projectId)}/previews`);
    return { ...out, previews: out.previews ?? [] };
  },
  approve: (envId: string, commit: string) => send<Preview>("POST", `/v1/environments/${enc(envId)}/preview/approve`, { commit }),
  remove: (envId: string, confirm: string) => send<void>("DELETE", `/v1/environments/${enc(envId)}/preview?confirm=${enc(confirm)}`),
  /** Project-scope config entry previews.enabled. */
  setEnabled: (projectId: string, on: boolean) => send<unknown>("PUT", `/v1/config/project/previews.enabled?id=${enc(projectId)}`, { value: on }),
};
