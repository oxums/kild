// The workflows REST seam (core/api/ops_workflows_api.go, D380). Reading needs
// Read on the environment, changing Deploy, a new token Manage. Live:
// workflows.changed on project.<id>.workflows names the runs that changed.
// ?mock=1 uses ./mock.ts, loaded on first use.
import {
  bulkWorkflowRuns,
  cancelWorkflowRun,
  getWorkflowLine,
  getWorkflowRun,
  getWorkflowStep,
  getWorkflowWebhook,
  listWorkflowRuns,
  listWorkflows,
  moveWorkflowRun,
  pauseWorkflowRun,
  pauseWorkflows,
  refreshWorkflows,
  renewWorkflowWebhookAddress,
  rerunWorkflowRun,
  resumeWorkflowRun,
  resumeWorkflows,
  retryWorkflowRun,
  revealWorkflowWebhookSecret,
  rotateWorkflowToken,
  sendWorkflowEvent,
  setWorkflowWebhookSecret,
  startWorkflow,
  testWorkflowWebhook,
} from "@/gen/api/sdk.gen";
import { backendOf, o } from "@/traces/http";
import type { BulkAction, RunAction, RunStatus, WorkflowEventIn, WorkflowLine, WorkflowRunPage, WorkflowRunView, WorkflowsChanged, WorkflowSent, WorkflowStart, WorkflowStarted, WorkflowStepView, WorkflowsView, WorkflowWebhook, WorkflowWebhookCall, WorkflowWebhookSecret } from "./types";

export interface RunQuery {
  environment?: string;
  service?: string;
  deployment?: string;
  workflow?: string;
  /** The value its limits count it under. */
  per?: string;
  status?: RunStatus[];
  q?: string;
}

export interface BulkInput extends RunQuery {
  action: BulkAction;
  /** These. Without them: all that fit the rest. */
  ids?: string[];
  /** With cancel: first undo what their steps have done. */
  undo?: boolean;
}

export interface WorkflowsApi {
  overview(projectId: string): Promise<WorkflowsView>;
  runs(projectId: string, query: RunQuery, before?: string): Promise<WorkflowRunPage>;
  run(projectId: string, run: string): Promise<WorkflowRunView>;
  /** Whole. position 0: the run's own input and result. */
  step(projectId: string, run: string, position: number): Promise<WorkflowStepView>;
  /** Answers with the run; rerun with the new one. step: rerun from there, 0 is the start. undo: cancel once its steps are undone. */
  act(projectId: string, run: string, action: RunAction, step?: number, undo?: boolean): Promise<WorkflowRunView>;
  /** Who waits for whom in a workflow with limits. */
  line(serviceId: string, workflow: string): Promise<WorkflowLine>;
  count(projectId: string, what: BulkInput): Promise<WorkflowsChanged>;
  bulk(projectId: string, what: BulkInput): Promise<WorkflowsChanged>;
  start(envId: string, body: WorkflowStart): Promise<WorkflowStarted>;
  send(envId: string, body: WorkflowEventIn): Promise<WorkflowSent>;
  hold(envId: string, reason?: string): Promise<void>;
  /** force: also what Kild holds itself. */
  goOn(envId: string, force?: boolean): Promise<void>;
  /** Asks the running version which workflows it has. */
  refresh(serviceId: string): Promise<void>;
  /** confirm: the service's name. */
  rotate(serviceId: string, confirm: string, redeploy: boolean): Promise<void>;
  /** The address of a webhook and its last calls. Deploy, as all of these. */
  hook(serviceId: string, workflow: string): Promise<WorkflowWebhook>;
  hookSecret(serviceId: string, workflow: string): Promise<WorkflowWebhookSecret>;
  /** secret: the sender's. Without it Kild makes one. now: the one before stops working at once. */
  setHookSecret(serviceId: string, workflow: string, body: { secret?: string; now?: boolean }): Promise<WorkflowWebhookSecret>;
  newHookAddress(serviceId: string, workflow: string): Promise<WorkflowWebhook>;
  /** A call as the sender makes it: a real run. */
  testHook(serviceId: string, workflow: string, body: unknown): Promise<WorkflowWebhookCall>;
}

const acts = { cancel: cancelWorkflowRun, pause: pauseWorkflowRun, resume: resumeWorkflowRun, retry: retryWorkflowRun, move: moveWorkflowRun, rerun: rerunWorkflowRun };
const data = async <T>(p: Promise<{ data: T }>) => (await p).data;

const live: WorkflowsApi = {
  overview: (id) => data(listWorkflows({ ...o, path: { id } })),
  runs: (id, query, before) => data(listWorkflowRuns({ ...o, path: { id }, query: { ...query, before } })),
  run: (id, run) => data(getWorkflowRun({ ...o, path: { id, run } })),
  step: (id, run, position) => data(getWorkflowStep({ ...o, path: { id, run, position } })),
  act: (id, run, action, step, undo) => data(acts[action]({ ...o, path: { id, run }, query: step || undo ? { step, undo: undo || undefined } : undefined })),
  line: (id, workflow) => data(getWorkflowLine({ ...o, path: { id, workflow } })),
  count: (id, body) => data(bulkWorkflowRuns({ ...o, path: { id }, body: { ...body, dryRun: true } })),
  bulk: (id, body) => data(bulkWorkflowRuns({ ...o, path: { id }, body })),
  start: (id, body) => data(startWorkflow({ ...o, path: { id }, body })),
  send: (id, body) => data(sendWorkflowEvent({ ...o, path: { id }, body })),
  hold: (id, reason) => data(pauseWorkflows({ ...o, path: { id }, body: { reason } })),
  goOn: (id, force) => data(resumeWorkflows({ ...o, path: { id }, body: { force } })),
  refresh: async (id) => void (await refreshWorkflows({ ...o, path: { id } })),
  rotate: async (id, confirm, redeploy) => void (await rotateWorkflowToken({ ...o, path: { id }, body: { confirm, redeploy } })),
  hook: (id, workflow) => data(getWorkflowWebhook({ ...o, path: { id, workflow } })),
  hookSecret: (id, workflow) => data(revealWorkflowWebhookSecret({ ...o, path: { id, workflow }, query: { confirm: true } })),
  setHookSecret: (id, workflow, body) => data(setWorkflowWebhookSecret({ ...o, path: { id, workflow }, body })),
  newHookAddress: (id, workflow) => data(renewWorkflowWebhookAddress({ ...o, path: { id, workflow } })),
  testHook: (id, workflow, body) => data(testWorkflowWebhook({ ...o, path: { id, workflow }, body: { data: body } })),
};

const b = backendOf<WorkflowsApi>(live, () => import("./mock").then((m) => m.mockWorkflows()));
/** Use this, never `live` or the mock directly. */
export const workflowsApi = b.api;
/** Tests: replace the backend. */
export const setWorkflowsApi = b.setOverride;
