// The automations REST seam (core/api/ops_automations.go, D354): a trigger, a
// prompt, a pull request. Reading needs project Read; everything else Edit.
// Live: automation.updated, automation.deleted and automation.run.updated on
// project.<id>.automations. ?mock=1 uses ./mock.ts, loaded on first use.
import * as sdk from "@/gen/api/sdk.gen";
import type {
  Automation,
  AutomationInput,
  AutomationOptions,
  AutomationProblem,
  AutomationRun,
  AutomationRunList,
  AutomationSaved,
  AutomationSecret,
  AutomationStart,
  AutomationTrigger,
  WebhookEventType,
} from "@/gen/api/types.gen";
import { backendOf, o } from "@/traces/http";

export type { Automation, AutomationInput, AutomationOptions, AutomationProblem, AutomationRun, AutomationRunList, AutomationSaved, AutomationSecret, AutomationStart, AutomationTrigger, WebhookEventType };
export type RunState = AutomationRun["state"];

export interface AutomationsApi {
  list(projectId: string): Promise<Automation[]>;
  /** Starting points, events, defaults, and what is missing. env: where it would work. */
  options(projectId: string, envId?: string): Promise<AutomationOptions>;
  create(projectId: string, body: AutomationInput): Promise<AutomationSaved>;
  /** Refused (412) when someone changed it since `a` was read. */
  update(a: Pick<Automation, "id" | "version">, body: AutomationInput): Promise<AutomationSaved>;
  /** name: what the person confirmed. */
  remove(id: string, name: string): Promise<void>;
  /** On the newest event that matches; also while it is off. */
  run(id: string): Promise<AutomationRun>;
  runs(id: string, after?: string): Promise<AutomationRunList>;
  getRun(id: string): Promise<AutomationRun>;
  cancel(runId: string): Promise<AutomationRun>;
  /** Shows the secret of an incoming address; rotate makes a new one and ends the old. */
  secret(id: string, trigger: string, rotate: boolean): Promise<AutomationSecret>;
}

const live: AutomationsApi = {
  list: async (id) => (await sdk.listAutomations({ ...o, path: { id } })).data.items,
  options: async (id, environment) => (await sdk.getAutomationOptions({ ...o, path: { id }, query: { environment } })).data,
  create: async (id, body) => (await sdk.createAutomation({ ...o, path: { id }, body })).data,
  update: async (a, body) => (await sdk.updateAutomation({ ...o, path: { id: a.id }, headers: { "If-Match": `"v${a.version}"` }, body })).data,
  remove: async (id, confirm) => void (await sdk.deleteAutomation({ ...o, path: { id }, query: { confirm } })),
  run: async (id) => (await sdk.runAutomation({ ...o, path: { id } })).data,
  runs: async (id, after) => (await sdk.listAutomationRuns({ ...o, path: { id }, query: { after } })).data,
  getRun: async (id) => (await sdk.getAutomationRun({ ...o, path: { id } })).data,
  cancel: async (id) => (await sdk.cancelAutomationRun({ ...o, path: { id } })).data,
  secret: async (id, trigger, rotate) => (await sdk.automationIncomingSecret({ ...o, path: { id, trigger }, query: { confirm: true, rotate } })).data,
};

const b = backendOf<AutomationsApi>(live, () => import("./mock").then((m) => m.mockAutomations()));
/** Use this, never `live` or the mock directly. */
export const automationsApi = b.api;
/** Tests: replace the backend. */
export const setAutomationsApi = b.setOverride;
