// Workflows and their runs as the API sends them (core/api/ops_workflows_api.go, D380).
import type { WorkflowBulkInBody, WorkflowRunView, WorkflowStep } from "@/gen/api/types.gen";

export type {
  Workflow,
  WorkflowApp,
  WorkflowCounts,
  WorkflowEnvProblem,
  WorkflowError,
  WorkflowEventIn,
  WorkflowGlance,
  WorkflowHook,
  WorkflowLimit,
  WorkflowLine,
  WorkflowLineKey,
  WorkflowOldVersion,
  WorkflowPausedEnv,
  WorkflowQueue,
  WorkflowRate,
  WorkflowRun,
  WorkflowRunPage,
  WorkflowRunView,
  WorkflowsChanged,
  WorkflowSchedule,
  WorkflowSent,
  WorkflowStart,
  WorkflowStarted,
  WorkflowStep,
  WorkflowStepView,
  WorkflowsView,
  WorkflowTry,
  WorkflowTurn,
  WorkflowVersion,
  WorkflowWebhook,
  WorkflowWebhookCall,
  WorkflowWebhookSecret,
} from "@/gen/api/types.gen";

export type RunStatus = WorkflowRunView["status"];
export type StepKind = WorkflowStep["kind"];
export type BulkAction = WorkflowBulkInBody["action"];
export type RunAction = BulkAction | "rerun";
