// Deploy gates REST seam (core/api/ops_gates.go): approvals policy, freeze and
// deploy windows, break glass, scheduled changes, start order. Approvals
// themselves are change requests (src/envs/api.ts). Same transport as envs.
import { call, enc, get, send } from "@/envs/api";
import type { SourceAccess } from "@/sources/types";

export type Trigger =
  "manual" | "push" | "update" | "iac" | "assistant" | "schedule" | "rollback";
export const TRIGGERS: { id: Trigger; label: string; hint: string }[] = [
  {
    id: "manual",
    label: "Manual deploys",
    hint: "deploy, redeploy, apply with deploy",
  },
  { id: "push", label: "Git pushes", hint: "a commit on a followed branch" },
  {
    id: "update",
    label: "Automatic updates",
    hint: "image tags and template versions",
  },
  { id: "iac", label: "IaC applies", hint: "kild apply of the project file" },
  {
    id: "assistant",
    label: "Assistant changes",
    hint: "changesets the assistant made",
  },
  { id: "schedule", label: "Scheduled changes", hint: "applied at a set time" },
  { id: "rollback", label: "Rollbacks", hint: "back to an earlier deployment" },
];
/** What needs approval when the rule lists no triggers (core/gates defaultTriggers). */
export const DEFAULT_TRIGGERS: Trigger[] = [
  "manual",
  "push",
  "update",
  "iac",
  "assistant",
  "schedule",
];

export interface ApprovalRule {
  enabled: boolean;
  users?: string[];
  roles?: string[];
  required?: number;
  allowSelf?: boolean;
  triggers?: Trigger[];
  destructiveOnly?: boolean;
  expiryMinutes?: number;
}

export interface Window {
  id?: string;
  name: string;
  kind: "deny" | "allow";
  schedule?: string;
  minutes?: number;
  from?: string;
  until?: string;
  timeZone?: string;
  exempt?: Trigger[];
  disabled?: boolean;
  workspace?: boolean;
}

export interface Policy {
  approval?: ApprovalRule;
  windows?: Window[];
  breakGlass?: { users?: string[]; roles?: string[] };
  onConflict?: "" | "rebase" | "fail";
  updatedAt?: string;
  updatedBy?: string;
}

export interface WindowState {
  blocked: boolean;
  reason?: string;
  until?: string;
  window?: string;
}

export interface WaitingDeployment {
  id: string;
  resourceId: string;
  state: string;
  message?: string;
  createdAt: string;
}

export interface Schedule {
  id: string;
  environmentId: string;
  changesetId: string;
  authorId: string;
  applyAt: string;
  timeZone?: string;
  onConflict?: "" | "rebase" | "fail";
  deploy: boolean;
  message?: string;
  changes: number;
  state: "scheduled" | "applied" | "failed" | "cancelled";
  note?: string;
  revision?: number;
}

export interface GatesView {
  policy: Policy;
  workspaceId: string;
  workspaceWindows: Window[];
  now: WindowState;
  waiting: WaitingDeployment[];
  schedules: Schedule[];
  canManage: boolean;
  canManageWorkspace: boolean;
  canBreakGlass: boolean;
  github: {
    approvals: boolean;
    writeAccessEnough: boolean;
    /** With approvals on: each source's approve-from-GitHub permission (GET /v1/sources/access). */
    access?: SourceAccess[];
  };
}

export interface WindowPreview {
  id?: string;
  name: string;
  error?: string;
  openNow: boolean;
  upcoming: { from: string; until: string }[];
}

export const gatesKey = (envId: string) => ["gates", envId] as const;
export const schedulesKey = (envId: string) => ["schedules", envId] as const;

export const gatesApi = {
  get: (envId: string) =>
    get<GatesView>(`/v1/environments/${enc(envId)}/gates`),
  put: (envId: string, policy: Policy, confirmWeaken = false) =>
    send<GatesView>("PUT", `/v1/environments/${enc(envId)}/gates`, {
      ...policy,
      confirmWeaken,
    }),
  previewWindows: (
    windows: Window[],
    count?: number,
    trigger: Trigger = "manual",
  ) =>
    send<{ now: WindowState; windows: WindowPreview[] }>(
      "POST",
      `/v1/gates/windows/preview`,
      { windows, trigger, count },
    ),
  workspaceWindows: (wsId: string) =>
    get<{ windows: Window[]; canManage: boolean }>(
      `/v1/workspaces/${enc(wsId)}/gates/windows`,
    ),
  putWorkspaceWindows: (
    wsId: string,
    windows: Window[],
    confirmWeaken = false,
  ) =>
    send<{ windows: Window[]; canManage: boolean }>(
      "PUT",
      `/v1/workspaces/${enc(wsId)}/gates/windows`,
      { windows, confirmWeaken },
    ),
  breakGlass: (deploymentId: string, reason: string) =>
    send<unknown>("POST", `/v1/deployments/${enc(deploymentId)}/break-glass`, {
      reason,
      confirm: true,
    }),
  schedules: async (envId: string) =>
    (await get<Schedule[] | null>(
      `/v1/environments/${enc(envId)}/schedules`,
    )) ?? [],
  schedule: (
    envId: string,
    input: {
      applyAt: string;
      timeZone?: string;
      onConflict?: string;
      deploy: boolean;
      message?: string;
      confirmDestructive?: boolean;
    },
  ) =>
    send<Schedule>("POST", `/v1/environments/${enc(envId)}/schedules`, input),
  cancelSchedule: (id: string) =>
    send<void>("DELETE", `/v1/schedules/${enc(id)}`),
  startOrder: (envId: string) =>
    get<{ start: string[][]; stop: string[][] }>(
      `/v1/environments/${enc(envId)}/start-order`,
    ),
  /** Project-scope config entries gates.github.* (PUT /v1/config/project/{key}). The caller asks first: write_access_enough is a dangerous setting. */
  setProjectConfig: async (projectId: string, key: string, value: boolean) => {
    await call(`/v1/config/project/${enc(key)}?id=${enc(projectId)}`, {
      method: "PUT",
      json: { value, confirm: true },
    });
  },
};
