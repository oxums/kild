// Imports from Railway, Heroku and CapRover (core/api/ops_imports.go).
import { call } from "./http";

export type ImportFrom = "railway" | "heroku" | "caprover";

export interface Unmapped {
  item: string;
  why: string;
}

export interface ImportResult {
  from: ImportFrom;
  source: string;
  envFiles?: Record<string, string>;
  config?: Record<string, Record<string, unknown>>;
  notes: string[];
  unmapped: Unmapped[];
}

export interface PlanResource {
  key: string;
  name: string;
  kind: string;
  image?: string;
  git?: { repo: string; ref?: string };
  domains?: { kind: string; port: number; host?: string }[];
  variables?: Record<string, string>;
}

export interface ImportPreview {
  result: ImportResult;
  plan: { resources: PlanResource[]; notes: string[] };
}

export interface ImportInput {
  from: ImportFrom;
  railway?: { token?: string; projectId?: string; environment?: string; config?: string; name?: string; repository?: string };
  heroku?: { appJson?: string; procfile?: string; configVars?: string; repository?: string; branch?: string };
  caprover?: { definition: string; appName?: string; repository?: string; branch?: string };
}

export const importsApi = {
  preview: (envId: string, input: ImportInput) => call<ImportPreview>(`/v1/environments/${encodeURIComponent(envId)}/imports/preview`, { method: "POST", json: input }),
  stage: (envId: string, r: ImportResult, skip: string[]) =>
    call<{ ids: Record<string, string> }>(`/v1/environments/${encodeURIComponent(envId)}/imports/stage`, {
      method: "POST",
      json: { source: r.source, envFiles: r.envFiles, config: r.config, skip },
    }),
};
